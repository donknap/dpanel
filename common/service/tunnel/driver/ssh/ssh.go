package ssh

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"

	"github.com/donknap/dpanel/common/service/ssh"
	"github.com/donknap/dpanel/common/service/tunnel/driver"
)

// New 接管已连接的专用客户端，不适用于共享客户端。
func New(client *ssh.Client) *SSH {
	return &SSH{client: client}
}

type SSH struct {
	client *ssh.Client
	ctx    context.Context
}

func (self *SSH) Open(ctx context.Context, dialList, listenList []net.Addr, dynamicDial bool, forward driver.Forward) error {
	client := self.client
	if client == nil || client.Conn == nil {
		return errors.New("SSH tunnel requires a connected client")
	}
	self.ctx = ctx
	forward.Start(5 * time.Second)
	// Listen 需要等待 SSH 对端确认。仅在初始化阶段允许超时关闭整个专用客户端。
	if len(listenList) > 0 {
		listenCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		stop := context.AfterFunc(listenCtx, client.Close)
		defer stop()
		for _, target := range listenList {
			remote, err := client.Conn.Listen(target.Network(), target.String())
			if err != nil {
				if listenCtx.Err() != nil {
					err = listenCtx.Err()
				}
				return fmt.Errorf("listen via SSH on %s: %w", target.String(), err)
			}
			forward.BindListener(target, &listener{Listener: remote, ctx: ctx, target: target})
		}
		if !stop() || listenCtx.Err() != nil {
			return listenCtx.Err()
		}
	}
	go func() {
		forward.Finish(client.Conn.Wait())
	}()
	return nil
}

func (self *SSH) Dial(ctx context.Context, target net.Addr) (driver.Conn, error) {
	conn, err := self.client.Conn.DialContext(ctx, target.Network(), target.String())
	if err != nil {
		return nil, err
	}
	slog.Info("SSH tunnel connected", "jump", self.client.Conn.RemoteAddr().String(), "target", target.Network()+"://"+target.String())
	return driver.NewChannelConn(self.ctx, conn, nil, target), nil
}

func (self *SSH) Close() error {
	if self.client != nil {
		self.client.Close()
	}
	return nil
}

type listener struct {
	net.Listener
	ctx    context.Context
	target net.Addr
}

func (self *listener) Accept() (driver.Conn, error) {
	conn, err := self.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return driver.NewChannelConn(self.ctx, conn, self.target, conn.RemoteAddr()), nil
}
