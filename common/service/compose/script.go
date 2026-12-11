package compose

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type Script struct {
	Init      string `json:"init,omitempty"`
	InitDone  bool   `json:"initDone,omitempty"`
	Install   string `json:"install,omitempty"`
	Upgrade   string `json:"upgrade,omitempty"`
	Uninstall string `json:"uninstall,omitempty"`
}

type ScriptStage string

const (
	ScriptInit      ScriptStage = "init"
	ScriptInstall   ScriptStage = "install"
	ScriptUninstall ScriptStage = "uninstall"
)

func (self Script) Validate() error {
	for _, name := range []string{self.Init, self.Install, self.Upgrade, self.Uninstall} {
		if name == "" {
			continue
		}
		if _, err := filepath.Localize(name); err != nil || name == "." || strings.ContainsAny(name, `\:`) {
			return fmt.Errorf("invalid compose script path %q", name)
		}
	}
	return nil
}

func (self *Script) Run(ctx context.Context, taskDir string, stage ScriptStage) error {
	if self == nil {
		return nil
	}
	var name string
	switch stage {
	case ScriptInit:
		name = self.Init
	case ScriptInstall:
		name = self.Install
	case ScriptUninstall:
		name = self.Uninstall
	default:
		return fmt.Errorf("unknown compose script stage %q", stage)
	}
	if name == "" {
		return nil
	}
	if err := self.Validate(); err != nil {
		return err
	}
	info, err := os.Lstat(taskDir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return os.ErrPermission
	}
	root, err := os.OpenRoot(taskDir)
	if err != nil {
		return err
	}
	defer root.Close()
	for dir := filepath.Dir(name); dir != "."; dir = filepath.Dir(dir) {
		info, err := root.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return os.ErrPermission
		}
	}
	info, err = root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return os.ErrPermission
	}
	file, err := root.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, openedInfo) {
		return os.ErrPermission
	}
	// 让 sh 读取已校验的文件，不重新按路径打开；保留脚本依赖的 $0 和工作目录。
	cmd := exec.CommandContext(ctx, "sh", "-s")
	cmd.Args[0] = filepath.Join(taskDir, name)
	cmd.Dir = taskDir
	cmd.Stdin = file
	slog.Debug("run compose script", "stage", stage, "taskDir", taskDir, "script", name)
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("compose %s script: %w", stage, err)
	}
	return nil
}
