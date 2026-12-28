package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	dockerclient "github.com/docker/docker/client"
	"github.com/donknap/dpanel/common/service/exec"
	containerexec "github.com/donknap/dpanel/common/service/exec/container"
	"github.com/donknap/dpanel/common/types/define"
)

// WithContainer 借用已有 Docker 连接，隧道只拥有本次 Exec 的管道。
func WithContainer(client *dockerclient.Client, containerID string) Option {
	return func() (Handler, error) {
		if client == nil || containerID == "" {
			return nil, errors.New("container tunnel requires a Docker client and container ID")
		}
		return &containerTunnel{client: client, containerID: containerID}, nil
	}
}

type containerTunnel struct {
	mu          sync.Mutex
	client      *dockerclient.Client
	containerID string
}

func (self *containerTunnel) Close() error {
	self.mu.Lock()
	self.client = nil
	self.mu.Unlock()
	return nil
}

func (self *containerTunnel) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	var target string
	switch network {
	case "tcp":
		host, port, err := net.SplitHostPort(address)
		if err != nil || host != "127.0.0.1" {
			return nil, errors.New("invalid container tunnel host")
		}
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return nil, errors.New("invalid container tunnel port")
		}
		target = fmt.Sprintf("TCP:127.0.0.1:%d", n)
	case "unix":
		if err := self.checkSocketPath(address); err != nil {
			return nil, err
		}
		target = "UNIX-CONNECT:" + address
	default:
		return nil, fmt.Errorf("unsupported container tunnel network: %s", network)
	}

	pipe, err := self.openPipe(ctx, target)
	if err != nil {
		return nil, err
	}
	return &containerConn{Pipe: pipe, remote: containerAddr(target)}, nil
}

func (self *containerTunnel) checkSocketPath(address string) error {
	// socat 会在同一个参数内解析地址分隔符和选项。
	if !path.IsAbs(address) || path.Clean(address) != address || strings.ContainsAny(address, ",:!\\\x00") {
		return errors.New("invalid container tunnel socket path")
	}
	return nil
}

func (self *containerTunnel) openPipe(ctx context.Context, target string) (exec.Pipe, error) {
	self.mu.Lock()
	client := self.client
	self.client = nil
	self.mu.Unlock()
	if client == nil {
		return nil, errors.New("container tunnel is no longer available")
	}

	// 仅建立 Exec 时跟随调用方取消，之后由连接或监听器持有管道。
	cmd, err := containerexec.New(
		containerexec.WithDockerClient(client),
		containerexec.WithContainerName(self.containerID),
		containerexec.WithCommandName("socat"),
		containerexec.WithArgs("STDIO", target),
		containerexec.WithPipeStderr(io.Discard),
		containerexec.WithCtx(context.WithoutCancel(ctx)),
	)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, define.DockerConnectServerTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = cmd.Close() })
	pipe, err := cmd.RunInPip()
	stop()
	if err != nil {
		_ = cmd.Close()
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		_ = pipe.Close()
		return nil, err
	}
	return pipe, nil
}

// Listen 只等待 Exec 接通。每个 socat 只接收一个客户端，绑定失败也由管道返回。
func (self *containerTunnel) Listen(ctx context.Context, network, address string) (net.Listener, error) {
	if network != "unix" {
		return nil, fmt.Errorf("container listen %s: %w", network, errors.ErrUnsupported)
	}
	if err := self.checkSocketPath(address); err != nil {
		return nil, err
	}
	pipe, err := self.openPipe(ctx, "UNIX-LISTEN:"+address+",mode=0600")
	if err != nil {
		return nil, err
	}

	// net/http 通过读截止时间中断 Keep-Alive 后台读取，不能直接阻塞在 Exec 的 io.Pipe 上。
	reader, writer := net.Pipe()
	conn := &containerSocket{
		Conn: reader,
		pipe: pipe,
		addr: &net.UnixAddr{Net: network, Name: address},
		done: make(chan struct{}),
	}
	go func() {
		defer writer.Close()
		n, err := io.Copy(writer, pipe)
		// Exec 在没有任何请求数据时就结束，即使没有退出码错误也要让监控退避。
		if n == 0 && err == nil {
			err = io.ErrUnexpectedEOF
		}
		conn.finish(err)
	}()
	return &containerListener{conn: conn}, nil
}

type containerConn struct {
	exec.Pipe
	remote containerAddr
}

func (self *containerConn) LocalAddr() net.Addr              { return containerAddr("dpanel") }
func (self *containerConn) RemoteAddr() net.Addr             { return self.remote }
func (self *containerConn) SetDeadline(time.Time) error      { return os.ErrNoDeadline }
func (self *containerConn) SetReadDeadline(time.Time) error  { return os.ErrNoDeadline }
func (self *containerConn) SetWriteDeadline(time.Time) error { return os.ErrNoDeadline }

type containerAddr string

func (containerAddr) Network() string     { return "docker-exec" }
func (self containerAddr) String() string { return string(self) }

type containerListener struct {
	conn   *containerSocket
	accept sync.Once
}

func (self *containerListener) Accept() (net.Conn, error) {
	var conn net.Conn
	self.accept.Do(func() { conn = self.conn })
	if conn != nil {
		select {
		case <-self.conn.done:
			return nil, self.conn.err
		default:
			return conn, nil
		}
	}
	// 后续 Accept 必须等到当前连接结束，否则 Serve 会提前返回并触发重复监听。
	<-self.conn.done
	return nil, self.conn.err
}

func (self *containerListener) Close() error   { return self.conn.Close() }
func (self *containerListener) Addr() net.Addr { return self.conn.addr }

type containerSocket struct {
	net.Conn
	pipe exec.Pipe
	addr *net.UnixAddr
	done chan struct{}
	once sync.Once
	err  error
}

func (self *containerSocket) LocalAddr() net.Addr  { return self.addr }
func (self *containerSocket) RemoteAddr() net.Addr { return containerAddr("container") }

// 响应直接写回 Exec，不经中间队列，关闭连接时也不会丢掉尚未转发的响应尾部。
func (self *containerSocket) Write(p []byte) (int, error) {
	n, err := self.pipe.Write(p)
	if err != nil {
		self.finish(err)
	}
	return n, err
}

func (self *containerSocket) SetDeadline(time.Time) error      { return os.ErrNoDeadline }
func (self *containerSocket) SetWriteDeadline(time.Time) error { return os.ErrNoDeadline }

func (self *containerSocket) Close() error { return self.finish(nil) }

func (self *containerSocket) finish(err error) error {
	var closeErr error
	self.once.Do(func() {
		closeErr = errors.Join(self.Conn.Close(), self.pipe.Close())
		self.err = errors.Join(err, closeErr)
		if self.err == nil {
			self.err = net.ErrClosed
		}
		close(self.done)
	})
	return closeErr
}
