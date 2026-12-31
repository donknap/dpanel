//go:build !windows

package tunnel

import (
	"context"
	"errors"
	"net"
)

const supportPipe = false

func listenPipe(string) (net.Listener, error)            { return nil, errors.ErrUnsupported }
func dialPipe(context.Context, string) (net.Conn, error) { return nil, errors.ErrUnsupported }
