package tunnel

import (
	"context"
	"errors"
	"net"
)

// Handler 供一次拨号或监听，成功后专用资源交给返回的连接或监听器。
// Close 只释放尚未交出的专用资源。
type Handler interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
	Listen(ctx context.Context, network, address string) (net.Listener, error)
	Close() error
}

type Option func() (Handler, error)

// New 接管 option 提供的专用资源，构造失败时释放已接收的资源。
func New(option Option) (Handler, error) {
	if option == nil {
		return nil, errors.New("tunnel option is required")
	}
	handler, err := option()
	if err != nil {
		if handler != nil {
			_ = handler.Close()
		}
		return nil, err
	}
	if handler == nil {
		return nil, errors.New("tunnel handler is required")
	}
	return handler, nil
}
