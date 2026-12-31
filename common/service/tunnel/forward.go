package tunnel

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
)

func (self *session) forward(address, localAddress string) error {
	if !self.multiDial {
		return errors.New("tunnel forward requires reuse")
	}
	target, err := parseEndpoint(address)
	if err != nil {
		return err
	}
	local, err := parseEndpoint(localAddress)
	if err != nil {
		return err
	}
	if self.listenerMap[target] != nil {
		if self.dialMap[target] {
			return errors.New("ambiguous tunnel forward direction")
		}
		if local.network == "npipe" && !supportPipe {
			return errors.ErrUnsupported
		}
		l, err := self.claimListener(target, true)
		if err != nil {
			return err
		}
		go self.serve(l, func() (net.Conn, error) {
			ctx, cancel := context.WithTimeout(self.ctx, self.timeout)
			defer cancel()
			if local.network == "npipe" {
				return dialPipe(ctx, local.address)
			}
			return (&net.Dialer{}).DialContext(ctx, local.network, local.address)
		})
		return nil
	}
	if !self.dialMap[target] {
		return errors.New("tunnel forward target is not registered")
	}
	self.mu.Lock()
	defer self.mu.Unlock()
	if err := self.Err(); err != nil {
		return err
	}
	if self.localMap[local] != nil {
		return errors.New("local address is already in use")
	}
	var l net.Listener
	if local.network == "npipe" {
		l, err = listenPipe(local.address)
	} else {
		l, err = (&net.ListenConfig{}).Listen(self.ctx, local.network, local.address)
	}
	if err != nil {
		return err
	}
	self.localMap[local] = l
	go self.serve(l, func() (net.Conn, error) { return self.Dial(self.ctx, address) })
	return nil
}

func (self *session) serve(l net.Listener, dial func() (net.Conn, error)) {
	for {
		incoming, err := l.Accept()
		if err != nil {
			if self.Err() == nil {
				self.Finish(err)
			}
			return
		}
		go func() {
			defer incoming.Close()
			outgoing, err := dial()
			if err != nil {
				if self.Err() == nil {
					slog.Warn("tunnel forward dial failed", "name", self.name, "error", err)
				}
				return
			}
			defer outgoing.Close()
			stop := context.AfterFunc(self.ctx, func() {
				_ = incoming.Close()
				_ = outgoing.Close()
			})
			defer stop()
			// 请求端半关闭后仍需把响应送完。单次连接失败不影响其他通道。
			done := make(chan error, 2)
			copyStream := func(dst, src net.Conn) {
				_, err := io.Copy(dst, src)
				if err == nil {
					if half, ok := dst.(interface{ CloseWrite() error }); ok {
						err = half.CloseWrite()
					} else {
						err = net.ErrClosed
					}
				}
				done <- err
			}
			go copyStream(incoming, outgoing)
			go copyStream(outgoing, incoming)
			if err = <-done; err == nil {
				err = <-done
			}
			if err != nil && self.Err() == nil && !errors.Is(err, net.ErrClosed) {
				slog.Debug("tunnel forward closed", "name", self.name, "error", err)
			}
		}()
	}
}
