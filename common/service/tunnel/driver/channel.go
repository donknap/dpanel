package driver

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

type localAddr struct{}

func (localAddr) Network() string { return "tunnel" }
func (localAddr) String() string  { return "local" }

type channelConn struct {
	net.Conn
	writer        net.Conn
	local, remote net.Addr
	readErr       error
	close         func() error
	done          chan struct{}
}

// NewChannelConn 为不支持截止时间的 SSH Channel 提供独立的读写超时。
// 分开读写两端，避免对端发送 EOF 后无法写回响应。主动拨号时没有本地监听地址。
func NewChannelConn(ctx context.Context, channel io.ReadWriteCloser, local, remote net.Addr) Conn {
	if local == nil {
		local = localAddr{}
	}
	reader, output := net.Pipe()
	writer, input := net.Pipe()
	conn := &channelConn{Conn: reader, writer: writer, local: local, remote: remote, done: make(chan struct{})}
	drain := make(chan error, 1)
	go func() {
		defer output.Close()
		_, conn.readErr = io.Copy(output, channel)
	}()
	go func() {
		defer input.Close()
		_, err := io.Copy(channel, input)
		if half, ok := channel.(interface{ CloseWrite() error }); ok && err == nil {
			err = half.CloseWrite()
		}
		drain <- err
	}()
	shutdown := sync.OnceValue(func() error {
		defer close(conn.done)
		_ = reader.Close()
		_ = writer.Close()
		// 先交付管道已接收的最后一段数据，但不能无限等待对端释放 SSH 窗口。
		var err error
		select {
		case err = <-drain:
		case <-ctx.Done():
			err = context.Cause(ctx)
		case <-time.After(5 * time.Second):
			err = os.ErrDeadlineExceeded
		}
		return errors.Join(err, channel.Close())
	})
	stop := context.AfterFunc(ctx, func() { _ = shutdown() })
	conn.close = func() error {
		stop()
		return shutdown()
	}
	return conn
}

func (self *channelConn) Read(p []byte) (int, error) {
	n, err := self.Conn.Read(p)
	// 只有拷贝协程写入 readErr 并关闭 output 后，管道读取才会返回 EOF。
	if err == io.EOF && self.readErr != nil {
		err = self.readErr
	}
	return n, err
}

func (self *channelConn) LocalAddr() net.Addr         { return self.local }
func (self *channelConn) RemoteAddr() net.Addr        { return self.remote }
func (self *channelConn) Write(p []byte) (int, error) { return self.writer.Write(p) }
func (self *channelConn) CloseWrite() error           { return self.writer.Close() }
func (self *channelConn) Close() error                { return self.close() }
func (self *channelConn) Done() <-chan struct{}       { return self.done }
func (self *channelConn) SetWriteDeadline(t time.Time) error {
	return self.writer.SetWriteDeadline(t)
}
func (self *channelConn) SetDeadline(t time.Time) error {
	return errors.Join(self.SetReadDeadline(t), self.SetWriteDeadline(t))
}
