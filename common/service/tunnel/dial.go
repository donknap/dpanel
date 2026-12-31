package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/donknap/dpanel/common/service/tunnel/driver"
)

func (self *session) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if network == "tcp4" || network == "tcp6" {
		network = "tcp"
	}
	return self.Dial(ctx, network+"://"+address)
}

func (self *session) Dial(ctx context.Context, address string) (_ net.Conn, err error) {
	if err := self.Err(); err != nil {
		return nil, err
	}
	if !self.multiDial {
		// 重复拨号不能触发失败清理，否则会断开第一次拨号的连接。
		if !self.dialStart.CompareAndSwap(false, true) {
			return nil, errors.New("tunnel already in use")
		}
		defer func() {
			if err != nil {
				self.Finish(err)
			}
		}()
	}
	target, err := parseEndpoint(address)
	if err != nil {
		return nil, err
	}
	if target.network == "npipe" || (!self.dynamicDial && !self.dialMap[target]) {
		return nil, errors.New("tunnel dial target is not registered")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, self.timeout)
	defer cancel()
	type result struct {
		conn driver.Conn
		err  error
	}
	// OpenChannel 无法单独取消，只关闭迟到的连接，不能取消其他调用方的会话。
	done := make(chan result)
	go func() {
		conn, err := self.driver.Dial(ctx, target)
		select {
		case done <- result{conn, err}:
		case <-ctx.Done():
			if conn != nil {
				_ = conn.Close()
			}
		}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-self.Done():
		return nil, self.Err()
	case r := <-done:
		if r.err != nil {
			return nil, fmt.Errorf("open tunnel to %s: %w", address, r.err)
		}
		if !self.multiDial {
			go func() {
				select {
				case <-r.conn.Done():
					_ = self.Close()
				case <-self.Done():
				}
			}()
		}
		return r.conn, nil
	}
}
