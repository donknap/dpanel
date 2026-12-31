package container

import (
	"context"
	"errors"
	"fmt"
	"net"

	containerexec "github.com/donknap/dpanel/common/service/exec/container"
	"github.com/donknap/dpanel/common/service/tunnel/driver"
	"golang.org/x/crypto/ssh"
)

// 端口只用于匹配 SSH 转发，面板不实际绑定这些端口。
const (
	containerForwardHost = "127.0.0.1"
	containerForwardPort = 10000
)

type channelAddress struct {
	Host       string
	Port       uint32
	OriginHost string
	OriginPort uint32
}

func (self *Container) registerForward(conn *ssh.ServerConn, requestList <-chan *ssh.Request, count int) error {
	for i := range count {
		req, ok := <-requestList
		if !ok {
			return conn.Wait()
		}
		var forward struct {
			Host string
			Port uint32
		}
		if req.Type != "tcpip-forward" || !req.WantReply || ssh.Unmarshal(req.Payload, &forward) != nil ||
			forward.Host != containerForwardHost || forward.Port != uint32(containerForwardPort+i) {
			_ = req.Reply(false, nil)
			return errors.New("unexpected container SSH forward")
		}
		if err := req.Reply(true, nil); err != nil {
			return err
		}
	}
	return nil
}

func (self *Container) Dial(ctx context.Context, target net.Addr) (driver.Conn, error) {
	if err := self.checkTarget(target); err != nil {
		return nil, err
	}
	value, ok := self.portMap.Load(target.String())
	if !ok {
		port, err := self.registerDial(ctx, target)
		if err != nil {
			return nil, err
		}
		value = port
	}
	port := value.(uint32)
	channel, requestList, err := self.conn.OpenChannel("forwarded-tcpip", ssh.Marshal(&channelAddress{
		Host: containerForwardHost, Port: port, OriginHost: containerForwardHost, OriginPort: port,
	}))
	if err != nil {
		return nil, err
	}
	go ssh.DiscardRequests(requestList)
	return driver.NewChannelConn(self.ctx, channel, nil, target), nil
}

func (self *Container) registerDial(ctx context.Context, target net.Addr) (uint32, error) {
	if self.controlPath == "" {
		return 0, errors.New("container dynamic dial is not enabled")
	}
	// 只有首次注册需要串行。已有地址直接开 Channel，不等待其他地址的 Exec。
	self.registerMu.Lock()
	defer self.registerMu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if port, ok := self.portMap.Load(target.String()); ok {
		return port.(uint32), nil
	}
	if self.nextPort > 65535 {
		return 0, errors.New("too many container tunnel forwards")
	}
	port := self.nextPort
	self.nextPort++
	self.pendingPort.Store(port)
	_, err := containerexec.QuickRun(ctx, self.client, self.containerID,
		"ssh", "-F", "none", "-S", self.controlPath, "-O", "forward",
		"-R", fmt.Sprintf("%s:%d:%s", containerForwardHost, port, target.String()), "dpanel@dpanel")
	pending := self.pendingPort.Swap(0)
	if err != nil {
		return 0, fmt.Errorf("register container dial: %w", err)
	}
	if pending != 0 {
		return 0, errors.New("container SSH did not register forward")
	}
	self.portMap.Store(target.String(), port)
	return port, nil
}
