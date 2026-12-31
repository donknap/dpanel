package container

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path"
	"strconv"
	"strings"

	"github.com/donknap/dpanel/common/service/exec"
	containerexec "github.com/donknap/dpanel/common/service/exec/container"
	"golang.org/x/crypto/ssh"
)

func (self *Container) checkTarget(target net.Addr) error {
	if target.Network() == "tcp" {
		host, port, err := net.SplitHostPort(target.String())
		if err != nil || host != containerForwardHost {
			return errors.New("invalid container tunnel host")
		}
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return errors.New("invalid container tunnel port")
		}
	} else if target.Network() != "unix" || !path.IsAbs(target.String()) || path.Clean(target.String()) != target.String() || strings.ContainsAny(target.String(), ":\\%$[]\x00\r\n") {
		// OpenSSH 会解析转发分隔符、转义和路径占位符。
		return errors.New("invalid container tunnel socket path")
	}
	return nil
}

func (self *Container) sshCommand(dialList, listenList []net.Addr, publicKey ssh.PublicKey) (exec.Executor, error) {
	if containerForwardPort+max(len(dialList), len(listenList)) > 65536 {
		return nil, errors.New("too many container tunnel forwards")
	}
	for _, list := range [][]net.Addr{dialList, listenList} {
		for _, target := range list {
			if err := self.checkTarget(target); err != nil {
				return nil, err
			}
		}
	}

	argList := []string{
		"-N", "-T", "-F", "none", "-o", "ProxyCommand=-", "-o", "BatchMode=yes",
		"-o", "ExitOnForwardFailure=yes", "-o", "StrictHostKeyChecking=yes",
		"-o", "UserKnownHostsFile=none", "-o", "GlobalKnownHostsFile=none",
		"-o", "KnownHostsCommand=/bin/echo dpanel " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(publicKey))),
		"-o", "StreamLocalBindMask=0177",
	}
	if self.controlPath != "" {
		argList = append(argList, "-M", "-S", self.controlPath)
	}
	var socketList []string
	for i, target := range listenList {
		if target.Network() == "unix" {
			socketList = append(socketList, target.String())
		}
		argList = append(argList, "-L", fmt.Sprintf("%s:%s:%d", target.String(), containerForwardHost, containerForwardPort+i))
	}
	for i, target := range dialList {
		argList = append(argList, "-R", fmt.Sprintf("%s:%d:%s", containerForwardHost, containerForwardPort+i, target.String()))
	}
	argList = append(argList, "dpanel@dpanel")
	command := "ssh"
	if len(socketList) > 0 {
		// StreamLocalBindUnlink 也会删除普通文件。只清理指定位置的旧 Socket，
		// 路径和 SSH 参数均通过 argv 传递，不拼入脚本。exec 后仍只有一个进程持有管道。
		command = "sh"
		prefix := []string{"-c", `while [ "$1" != -- ]; do
	if [ -S "$1" ] && [ ! -L "$1" ]; then rm -f "$1" || exit 1; fi
	shift
done
shift
exec ssh "$@"`, "ssh"}
		prefix = append(prefix, socketList...)
		argList = append(append(prefix, "--"), argList...)
	}
	return containerexec.New(
		containerexec.WithDockerClient(self.client), containerexec.WithContainerName(self.containerID),
		containerexec.WithCommandName(command), containerexec.WithArgs(argList...),
		containerexec.WithPipeStderr(exec.StderrLogger{Logger: slog.With("command", "container ssh", "container", self.containerID)}),
	)
}
