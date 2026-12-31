package container

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"path"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/containerd/errdefs"
	dockerclient "github.com/docker/docker/client"
	containerexec "github.com/donknap/dpanel/common/service/exec/container"
	"github.com/donknap/dpanel/common/service/tunnel/driver"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

type Target struct {
	Client      *dockerclient.Client
	ContainerID string
	ControlDir  string
}

func (self Target) NewDriver(ctx context.Context) (driver.Driver, error) {
	if self.Client == nil || self.ContainerID == "" || !path.IsAbs(self.ControlDir) || path.Clean(self.ControlDir) != self.ControlDir {
		return nil, errors.New("invalid container tunnel target")
	}
	ctx, cancel := context.WithTimeout(ctx, define.DockerConnectServerTimeout)
	defer cancel()
	if _, err := containerexec.QuickRun(ctx, self.Client, self.ContainerID, "mkdir", "-p", self.ControlDir); err != nil {
		return nil, fmt.Errorf("prepare container tunnel directory: %w", err)
	}
	return New(self.Client, self.ContainerID, Option{ControlDir: self.ControlDir}), nil
}

func (self Target) Exists(ctx context.Context) (bool, error) {
	if self.Client == nil || self.ContainerID == "" {
		return false, errors.New("invalid container tunnel target")
	}
	ctx, cancel := context.WithTimeout(ctx, define.DockerConnectServerTimeout)
	defer cancel()
	_, err := self.Client.ContainerInspect(ctx, self.ContainerID)
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

type Container struct {
	ctx         context.Context
	controlDir  string
	client      *dockerclient.Client
	containerID string
	conn        *ssh.ServerConn
	controlPath string
	portMap     sync.Map
	registerMu  sync.Mutex
	nextPort    uint32
	pendingPort atomic.Uint32
}

// New 借用已有 Docker 客户端。监听和控制 Socket 的运行目录由调用方准备。
func New(client *dockerclient.Client, containerID string, optionList ...Option) *Container {
	c := &Container{client: client, containerID: containerID}
	for _, option := range optionList {
		c.controlDir = option.ControlDir
	}
	return c
}

func (self *Container) Open(ctx context.Context, dialList, listenList []net.Addr, dynamicDial bool, forward driver.Forward) error {
	if self.client == nil || self.containerID == "" {
		return errors.New("container tunnel requires a Docker client and container ID")
	}
	if dynamicDial {
		if !path.IsAbs(self.controlDir) || path.Clean(self.controlDir) != self.controlDir || strings.ContainsAny(self.controlDir, "%$\x00\r\n") {
			return errors.New("container dynamic dial requires an absolute control directory")
		}
		self.controlPath = path.Join(self.controlDir, "ssh-"+uuid.NewString()+".sock")
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		return err
	}
	// 服务端只接入本次 Exec 的专用管道。容器只信任本次生成的主机公钥。
	server := &ssh.ServerConfig{NoClientAuth: true}
	server.AddHostKey(signer)
	cmd, err := self.sshCommand(dialList, listenList, signer.PublicKey())
	if err != nil {
		return err
	}
	self.ctx = ctx
	openCtx, cancel := context.WithTimeout(ctx, define.DockerConnectServerTimeout)
	defer cancel()
	stop := context.AfterFunc(openCtx, func() { _ = cmd.Close() })
	defer stop()
	pipe, err := cmd.RunInPip()
	if err != nil {
		_ = cmd.Close()
		return fmt.Errorf("start container SSH: %w", err)
	}
	conn, channelList, requestList, err := ssh.NewServerConn(&containerConn{Pipe: pipe, remote: containerAddr(self.containerID)}, server)
	if err != nil {
		if openCtx.Err() != nil {
			err = openCtx.Err()
		}
		return fmt.Errorf("container SSH handshake: %w", err)
	}
	self.conn = conn
	forward.Start(define.DockerConnectServerTimeout)
	listenerMap := make(map[uint32]net.Addr)
	for i, target := range listenList {
		listenerMap[uint32(containerForwardPort+i)] = target
		forward.BindListener(target, nil)
	}
	self.nextPort = containerForwardPort + uint32(len(dialList))
	for i, target := range dialList {
		self.portMap.Store(target.String(), uint32(containerForwardPort+i))
	}
	go func() {
		for channel := range channelList {
			var target channelAddress
			if channel.ChannelType() != "direct-tcpip" || ssh.Unmarshal(channel.ExtraData(), &target) != nil ||
				target.Host != containerForwardHost || listenerMap[target.Port] == nil {
				_ = channel.Reject(ssh.Prohibited, "forward not permitted")
				continue
			}
			local := listenerMap[target.Port]
			forward.Offer(local, func() (driver.Conn, error) {
				conn, requestList, err := channel.Accept()
				if err != nil {
					return nil, err
				}
				go ssh.DiscardRequests(requestList)
				return driver.NewChannelConn(self.ctx, conn, local, containerAddr(self.containerID)), nil
			}, func() {
				_ = channel.Reject(ssh.ResourceShortage, "listener unavailable")
			})
		}
		forward.Finish(conn.Wait())
	}()
	err = self.registerForward(conn, requestList, len(dialList))
	go func() {
		for req := range requestList {
			var target struct {
				Host string
				Port uint32
			}
			// 只接受本次 -O forward 对应的请求，不在面板实际绑定端口。
			ok := req.Type == "tcpip-forward" && req.WantReply && ssh.Unmarshal(req.Payload, &target) == nil &&
				target.Host == containerForwardHost && target.Port != 0 && self.pendingPort.CompareAndSwap(target.Port, 0)
			_ = req.Reply(ok, nil)
		}
	}()
	// OpenSSH 先绑定 -L 再注册 -R。仅有 -L 或需要控制 Socket 时，等待客户端进入事件循环，
	// 即使全局请求收到否定答复，也说明客户端已完成绑定。
	if err == nil && (len(dialList) == 0 || dynamicDial) {
		_, _, err = conn.SendRequest("keepalive@openssh.com", true, nil)
	}
	if err == nil && dynamicDial {
		// OpenSSH 可能在控制 Socket 创建失败后继续运行，不能把这种会话交给调用方。
		_, err = containerexec.QuickRun(openCtx, self.client, self.containerID,
			"ssh", "-F", "none", "-S", self.controlPath, "-O", "check", "dpanel@dpanel")
	}
	stop()
	if openCtx.Err() != nil {
		err = openCtx.Err()
	}
	if err != nil {
		return fmt.Errorf("register container forward: %w", err)
	}
	return nil
}

func (self *Container) Close() error {
	if self.conn != nil {
		return self.conn.Close()
	}
	return nil
}
