package exec

import (
	"bytes"
	"io"
	"log/slog"

	"github.com/creack/pty"
)

type Executor interface {
	// Run 执行一条命令，不关心输出信息，只关心执行是否成功
	Run() error
	RunWithResult() ([]byte, error)
	RunInPip() (Pipe, error)
	RunInReadPip() (io.ReadCloser, error)
	RunInTerminal(size *pty.Winsize) (io.Reader, io.WriteCloser, error)
	ResizeTerminal(size *pty.Winsize) error
	Kill() error
	Close() error
	String() string
	AppendEnv(env []string)
	AppendSystemEnv()
	WorkDir(path string)
}

type Pipe interface {
	io.ReadWriteCloser
	CloseWrite() error
}

type StderrLogger struct {
	Logger *slog.Logger
}

func (self StderrLogger) Write(p []byte) (int, error) {
	if message := bytes.TrimSpace(p); len(message) > 0 {
		self.Logger.Warn("command stderr", "error", string(message))
	}
	return len(p), nil
}
