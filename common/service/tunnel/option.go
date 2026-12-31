package tunnel

import (
	"errors"
	"fmt"
	"net"
	"path"
	"strconv"
	"strings"
)

type endpoint struct {
	network string
	address string
}

func (self endpoint) Network() string { return self.network }
func (self endpoint) String() string  { return self.address }

type Option struct {
	name        *string
	dial        string
	listen      string
	forward     *forwardOption
	dynamicDial bool
	multiDial   bool
}

type forwardOption struct {
	address      string
	localAddress string
}

// WithMultiDial 允许多次拨号、监听和转发，由创建者关闭隧道。默认只允许一次拨号，连接关闭时释放隧道。
func WithMultiDial() Option { return Option{multiDial: true} }

// WithName 指定进程内唯一的隧道名称，未指定时由 New 生成。
func WithName(name string) Option { return Option{name: &name} }

// WithDial 预先注册目标，不主动连接服务。
func WithDial(address string) Option { return Option{dial: address} }

// WithDynamicDial 允许首次拨号时注册新的目标，默认只允许 WithDial 声明的地址。
func WithDynamicDial() Option { return Option{dynamicDial: true} }

// WithListen 在对端监听，由 Listen 或 WithForward 接收连接。
func WithListen(address string) Option { return Option{listen: address} }

// WithForward 将已声明的通道关联到本地地址。WithDial 在本地监听，WithListen 向本地拨号。
func WithForward(address, localAddress string) Option {
	return Option{forward: &forwardOption{address: address, localAddress: localAddress}}
}

func parseEndpoint(uri string) (endpoint, error) {
	network, address, ok := strings.Cut(uri, "://")
	if !ok || address == "" || strings.ContainsAny(address, "\x00\r\n") {
		return endpoint{}, errors.New("invalid tunnel address")
	}
	switch network {
	case "tcp":
		host, port, err := net.SplitHostPort(address)
		if err != nil || host == "" || strings.ContainsAny(host, " /\\@?#") {
			return endpoint{}, errors.New("invalid tunnel host")
		}
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return endpoint{}, errors.New("invalid tunnel port")
		}
		address = net.JoinHostPort(host, strconv.FormatUint(n, 10))
	case "unix":
		if !path.IsAbs(address) || address == "/" || path.Clean(address) != address {
			return endpoint{}, errors.New("invalid tunnel socket path")
		}
	case "npipe":
		name, ok := strings.CutPrefix(address, "//./pipe/")
		if !ok || name == "" || strings.ContainsAny(name, `/\`) {
			return endpoint{}, errors.New("invalid tunnel pipe name")
		}
		address = `\\.\pipe\` + name
	default:
		return endpoint{}, fmt.Errorf("unsupported tunnel network: %s", network)
	}
	return endpoint{network, address}, nil
}
