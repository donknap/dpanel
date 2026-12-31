package tunnel

import (
	"context"
	"net"

	winio "github.com/Microsoft/go-winio"
)

const supportPipe = true

func listenPipe(address string) (net.Listener, error) {
	return winio.ListenPipe(address, nil)
}

func dialPipe(ctx context.Context, address string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, address)
}
