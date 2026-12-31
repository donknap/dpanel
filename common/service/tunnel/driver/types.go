package driver

import (
	"context"
	"net"
	"time"
)

// Conn 的 Done 在连接关闭后通知，不因单向 EOF 或 CloseWrite 触发。
type Conn interface {
	net.Conn
	Done() <-chan struct{}
}

type Listener interface {
	Accept() (Conn, error)
	Close() error
}

type Driver interface {
	// Open 的 ctx 控制整个会话，Dial 的 ctx 只控制本次建连。
	Open(ctx context.Context, dialList, listenList []net.Addr, dynamicDial bool, forward Forward) error
	Dial(ctx context.Context, target net.Addr) (Conn, error)
	Close() error
}

// Forward 由隧道实现。驱动只负责接通传输、注册转发和交付新连接。
type Forward interface {
	Start(time.Duration)
	BindListener(net.Addr, Listener)
	Offer(target net.Addr, accept func() (Conn, error), reject func())
	Finish(error)
}
