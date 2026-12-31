package container

import (
	"net"
	"os"
	"time"

	"github.com/donknap/dpanel/common/service/exec"
)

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
