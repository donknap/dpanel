package compose

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/compose-spec/compose-go/v2/paths"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/docker"
	types2 "github.com/donknap/dpanel/common/service/docker/types"
	"github.com/donknap/dpanel/common/types/define"
)

type Task struct {
	dockerSdk    *docker.Client
	model        map[string]any
	loadOption   *loader.Options
	Name         string
	Project      *types.Project
	ComposeFiles []string
	WorkingDir   string
	Environment  []types2.EnvItem
}

func (self Task) GetYaml() [2]string {
	yaml := [2]string{}
	for index, composeFile := range self.ComposeFiles {
		if index >= len(yaml) {
			break
		}
		if content, err := os.ReadFile(composeFile); err == nil {
			yaml[index] = string(content)
		}
	}
	return yaml
}

func (self Task) GetDefaultEnv() (envFile string, envFileContent []byte, err error) {
	envFile = filepath.Join(filepath.Dir(self.ComposeFiles[0]), define.ComposeDefaultEnvFileName)
	envFileContent, err = os.ReadFile(envFile)
	if errors.Is(err, os.ErrNotExist) {
		return envFile, nil, nil
	}
	return envFile, envFileContent, err
}

type DeployOption struct {
	Up              *bool    `json:"up,omitempty"`
	Build           *bool    `json:"build,omitempty"`
	ForceRecreate   *bool    `json:"forceRecreate,omitempty"`
	PullPolicy      string   `json:"pullPolicy,omitempty" binding:"omitempty,oneof=always never"`
	PullImage       bool     `json:"pullImage"`
	RemoveOrphans   bool     `json:"removeOrphans"`
	ServiceNameList []string `json:"deployServiceName"`
}

func (option DeployOption) BuildOnly() (bool, error) {
	if option.Up == nil {
		// 旧请求的 build 表示仅构建，而不是 up 命令的构建选项。
		return option.Build != nil && *option.Build, nil
	}
	if !*option.Up && option.Build != nil && !*option.Build {
		return false, errors.New("compose: up and build cannot both be false")
	}
	return !*option.Up, nil
}

func (option DeployOption) EnableBuild() bool {
	return option.Up == nil || option.Build == nil || *option.Build
}

func (self Task) Deploy(option DeployOption) (io.ReadCloser, error) {
	buildOnly, err := option.BuildOnly()
	if err != nil {
		return nil, err
	}
	var cmd []string
	if buildOnly {
		cmd = []string{"build"}
	} else {
		cmd = []string{"up", "-d"}
		// 旧请求未指定重建选项时，沿用强制重建行为。
		if option.ForceRecreate == nil || *option.ForceRecreate {
			cmd = append(cmd, "--force-recreate")
		}
		if option.EnableBuild() {
			cmd = append(cmd, "--build")
		} else {
			cmd = append(cmd, "--no-build")
		}
		if option.PullPolicy != "" {
			cmd = append(cmd, "--pull", option.PullPolicy)
		} else if option.PullImage {
			cmd = append(cmd, "--pull", types.PullPolicyAlways)
		}
		if option.RemoveOrphans {
			cmd = append(cmd, "--remove-orphans")
		}
	}
	if len(option.ServiceNameList) > 0 {
		if _, err := self.Project.GetServices(option.ServiceNameList...); err != nil {
			return nil, err
		}
		cmd = append(cmd, "--")
		cmd = append(cmd, option.ServiceNameList...)
	} else if len(self.Project.DisabledServiceNames()) > 0 {
		cmd = append(cmd, self.Project.ServiceNames()...)
	}
	return self.runCommand(cmd)
}

// ValidateRelativeBindMounts 如果没有显未挂载目录，不可以使用相对目录
func (self Task) ValidateRelativeBindMounts() error {
	for serviceName, service := range self.Project.AllServices() {
		for _, volume := range service.Volumes {
			if volume.Type != types.VolumeTypeBind {
				continue
			}
			source := paths.ExpandUser(volume.Source)
			if source == "" || filepath.IsAbs(source) || paths.IsWindowsAbs(source) {
				continue
			}
			if !strings.HasPrefix(filepath.Clean(self.WorkingDir), define.ComposeVolumeCheckPath+string(filepath.Separator)) {
				return nil
			}
			return function.ErrorMessage(
				define.ErrorMessageComposeRelativeBindOnVolume,
				serviceName, volume.Source, volume.Target,
			)
		}
	}
	return nil
}

// GetProtectEntryList 返回同步时应保留的一级入口。引用整个任务目录或其上级时，不能清理任何入口。
func (self *Task) GetProtectEntryList() ([]string, error) {
	root := function.PathSeparatorToSlash(self.WorkingDir)
	if converted, ok := function.WindowsPathToSlash(root); ok {
		root = converted
	}
	if !path.IsAbs(root) {
		return nil, fmt.Errorf("invalid compose working directory %q", self.WorkingDir)
	}
	// 相对路径以部署工作目录为准，部分依赖已由 Compose 展开为面板侧的绝对路径。
	rootList := []string{root}
	panelRoot := function.PathSeparatorToSlash(self.Project.WorkingDir)
	if converted, ok := function.WindowsPathToSlash(panelRoot); ok {
		panelRoot = converted
	}
	if panelRoot != root && path.IsAbs(panelRoot) {
		rootList = append(rootList, panelRoot)
	}
	var sourceList, ignoreList []string
	addBuildContext := func(buildContext string) {
		// 与 Compose 的路径解析一致，远程和服务构建上下文不是任务目录中的文件。
		if strings.Contains(buildContext, "://") || strings.HasPrefix(buildContext, types.ServicePrefix) ||
			strings.HasPrefix(buildContext, "git@") || strings.HasPrefix(buildContext, "github.com/") {
			return
		}
		sourceList = append(sourceList, buildContext)
	}
	for _, service := range self.Project.AllServices() {
		for _, mount := range service.Volumes {
			if mount.Type == types.VolumeTypeBind {
				sourceList = append(sourceList, mount.Source)
			}
		}
		for _, envFile := range service.EnvFiles {
			sourceList = append(sourceList, envFile.Path)
		}
		sourceList = append(sourceList, service.LabelFiles...)
		if service.Build == nil {
			continue
		}
		buildContext := service.Build.Context
		if buildContext == "" {
			buildContext = "."
		}
		addBuildContext(buildContext)
		for _, additionalContext := range service.Build.AdditionalContexts {
			addBuildContext(additionalContext)
		}
	}
	for _, config := range self.Project.Configs {
		if config.File != "" {
			sourceList = append(sourceList, config.File)
		}
	}
	for _, secret := range self.Project.Secrets {
		if secret.File != "" {
			sourceList = append(sourceList, secret.File)
		}
	}
	for _, volume := range self.Project.Volumes {
		flags := strings.Split(volume.DriverOpts["o"], ",")
		if (volume.Driver == "" || volume.Driver == "local") && (slices.Contains(flags, "bind") || slices.Contains(flags, "rbind")) {
			sourceList = append(sourceList, volume.DriverOpts["device"])
		}
	}
	for _, source := range sourceList {
		// Linux 文件名可包含反斜杠，不能把这样的路径误当作另一个一级目录。
		if strings.Contains(source, `\`) && !paths.IsWindowsAbs(source) && !paths.IsWindowsAbs(self.WorkingDir) && filepath.Separator != '\\' {
			return nil, fmt.Errorf("ambiguous compose source path %q", source)
		}
		source = function.PathSeparatorToSlash(paths.ExpandUser(source))
		if source == "" || strings.HasPrefix(source, "~") {
			return nil, fmt.Errorf("cannot determine compose source path %q", source)
		}
		if converted, ok := function.WindowsPathToSlash(source); ok {
			source = converted
		}
		if !path.IsAbs(source) {
			source = path.Join(root, source)
		}
		source = path.Clean(source)
		// 按组件比较；盘符路径和大小写不敏感的文件系统也不能漏掉保护项。
		parts := strings.FieldsFunc(source, func(r rune) bool { return r == '/' })
		for _, base := range rootList {
			baseParts := strings.FieldsFunc(path.Clean(base), func(r rune) bool { return r == '/' })
			n := min(len(parts), len(baseParts))
			if !slices.EqualFunc(baseParts[:n], parts[:n], strings.EqualFold) {
				continue
			}
			if len(parts) <= len(baseParts) {
				return []string{"."}, nil
			}
			if !slices.Contains(ignoreList, parts[n]) {
				ignoreList = append(ignoreList, parts[n])
			}
		}
	}
	return ignoreList, nil
}

func (self Task) CreateBindPath() {
	if self.dockerSdk.DockerEnv.IsRemote() {
		return
	}
	for _, service := range self.Project.Services {
		for _, volume := range service.Volumes {
			if volume.Type != types.VolumeTypeBind || volume.Source == "" {
				continue
			}
			source := paths.ExpandUser(volume.Source)
			if !filepath.IsAbs(source) {
				if _, windowsPath := function.WindowsPathToSlash(source); !windowsPath {
					source = filepath.Join(function.SlashPathToSystem(self.WorkingDir), source)
				}
			}
			if converted, ok := function.WindowsPathToSlash(source); ok && function.IsRunInDocker() {
				source = filepath.Join("/mnt/host", strings.TrimPrefix(converted, "/"))
			}
			if filepath.IsAbs(source) {
				if err := os.MkdirAll(source, os.ModePerm); err != nil {
					slog.Warn("compose create bind path", "path", source, "error", err)
				}
			}
		}
	}
}

func (self Task) Destroy(deleteImage bool, deleteVolume bool) (io.ReadCloser, error) {
	cmd := []string{
		//"--progress", "tty",
		"down", "--remove-orphans",
	}
	// 删除compose 前需要先把关联的已有容器网络退出
	for _, item := range self.Project.Networks {
		for _, serviceItem := range self.Project.Services {
			for _, linkItem := range serviceItem.ExternalLinks {
				links := strings.Split(linkItem, ":")
				if len(links) == 2 {
					_ = self.dockerSdk.Client.NetworkDisconnect(self.dockerSdk.Ctx, item.Name, links[0], true)
				}
			}
		}
	}

	if deleteImage {
		cmd = append(cmd, "--rmi", "all")
	}

	if deleteVolume {
		cmd = append(cmd, "--volumes")
	}

	if !function.IsEmptyArray(self.Project.DisabledServiceNames()) {
		cmd = append(cmd, self.Project.DisabledServiceNames()...)
	}

	return self.runCommand(cmd)
}

func (self Task) Ctrl(op string) (io.ReadCloser, error) {
	cmd := []string{
		//"--progress", "tty",
		op,
	}
	return self.runCommand(cmd)
}

func (self Task) Logs(tail int, showTime, follow bool) (io.ReadCloser, error) {
	cmd := []string{
		//"--progress", "tty",
		"logs",
	}
	if tail > 0 {
		cmd = append(cmd, "--tail", fmt.Sprintf("%d", tail))
	}
	if showTime {
		cmd = append(cmd, "-t")
	}
	if follow {
		cmd = append(cmd, "-f")
	}
	return self.runCommand(cmd)
}

func (self Task) runCommand(command []string) (io.ReadCloser, error) {
	sourceDir := filepath.Dir(self.ComposeFiles[0])
	workingDir := function.SlashPathToSystem(self.WorkingDir)
	if hostDir, ok := function.WindowsPathToSlash(self.WorkingDir); ok && function.IsRunInDocker() {
		workingDir = filepath.Join("/mnt/host", strings.TrimPrefix(hostDir, "/"))
	}
	cmd := make([]string, 0)
	cmd = append(cmd, "--project-directory", workingDir)
	for _, file := range self.ComposeFiles {
		cmd = append(cmd, "-f", file)
	}
	cmd = append(cmd, "-p", self.Project.Name)
	for _, envFileName := range []string{
		".env",
	} {
		envFilePath := filepath.Join(sourceDir, envFileName)
		_, err := os.Stat(envFilePath)
		if err == nil {
			cmd = append(cmd, "--env-file", envFilePath)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	cmd = append(cmd, command...)
	exec, err := self.dockerSdk.Compose(cmd...)
	if err != nil {
		return nil, err
	}
	if self.Project.Environment != nil {
		exec.AppendEnv(function.PluckMapWalkArray(self.Project.Environment, func(k string, v string) (string, bool) {
			return fmt.Sprintf("%s=%s", k, v), true
		}))
	}
	exec.WorkDir(sourceDir)
	return exec.RunInReadPip()
}

// GetService 区别于 Project.GetService 方法，此方法会将扩展信息一起返回
func (self Task) GetService(name string) (types.ServiceConfig, ExtService, error) {
	service, err := self.Project.GetService(name)
	if err != nil {
		return types.ServiceConfig{}, ExtService{}, err
	}

	ext := ExtService{}
	exists, err := service.Extensions.Get(ExtensionServiceName, &ext)
	if err == nil && exists {
		return service, ext, nil
	}
	return service, ExtService{}, nil
}
