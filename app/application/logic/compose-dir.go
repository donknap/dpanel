package logic

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/paths"
	commonlogic "github.com/donknap/dpanel/app/common/logic"
	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/entity"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/agent/factor"
	"github.com/donknap/dpanel/common/service/docker"
	serviceafs "github.com/donknap/dpanel/common/service/fs/afs"
	"github.com/donknap/dpanel/common/service/fs/dockerfs"
	"github.com/donknap/dpanel/common/service/storage"
	sourcesync "github.com/donknap/dpanel/common/service/sync"
	"github.com/donknap/dpanel/common/types/define"
	"gorm.io/gorm"
)

type ComposeDir struct{}

// GetRootPath 返回面板存储根目录和对应的宿主机根目录。无法映射时只返回存储目录。
func (self ComposeDir) GetRootPath(dockerEnvName string) (storageDir, hostDir string) {
	name := "compose"
	if dockerEnvName != "" && dockerEnvName != define.DockerDefaultClientName {
		name += "-" + dockerEnvName
	}
	storageDir = filepath.Join(storage.Local{}.GetStorageLocalPath(), name)
	absoluteDir, err := filepath.Abs(storageDir)
	if err != nil {
		return storageDir, ""
	}
	if !function.IsRunInDocker() {
		return storageDir, filepath.ToSlash(absoluteDir)
	}

	// 独立挂载会遮蔽上层挂载，只采用覆盖该目录的最具体挂载。
	dpanelInfo := commonlogic.Setting{}.GetDPanelInfo()
	mountDestination := ""
	for _, mount := range dpanelInfo.ContainerInfo.Mounts {
		destination := filepath.Clean(mount.Destination)
		if !filepath.IsAbs(destination) || len(destination) <= len(mountDestination) {
			continue
		}
		relativeDir, err := filepath.Rel(destination, absoluteDir)
		if err != nil || !filepath.IsLocal(relativeDir) {
			continue
		}
		mountDestination = destination
		hostDir = ""
		source := function.PathSeparatorToSlash(mount.Source)
		switch mount.Type {
		case "bind":
			if filepath.IsAbs(source) || paths.IsWindowsAbs(source) {
				hostDir = source
				if relativeDir != "." {
					hostDir = path.Join(source, filepath.ToSlash(relativeDir))
				}
			}
		case "volume":
			hostDir = path.Join(define.ComposeVolumeCheckPath, dockerEnvName)
		}
	}
	return storageDir, hostDir
}

// GetTaskPath 只计算 YAML 存储目录和部署工作目录，不要求文件或目录已存在。
func (self ComposeDir) GetTaskPath(composeRow *entity.Compose) (storageDir, workingDir string, err error) {
	if composeRow == nil || composeRow.Setting == nil {
		return "", "", errors.New("invalid compose task")
	}
	setting := composeRow.Setting
	if !function.IsSafeString(composeRow.Name, function.StringRuleName) || len(setting.Uri) == 0 || setting.Uri[0] == "" {
		return "", "", errors.New("invalid compose configuration path")
	}
	uri := function.PathSeparatorToSlash(setting.Uri[0])
	if fileName := path.Base(uri); !filepath.IsLocal(fileName) || fileName == "." {
		return "", "", errors.New("invalid compose configuration path")
	}
	if setting.Type == accessor.ComposeTypeOutPath {
		// 接管只改变 YAML 存储位置，相对挂载仍以原 URI 所在目录为基准。
		workingDir = path.Dir(uri)
		if !setting.IsDelegate() {
			return filepath.Dir(function.SlashPathToSystem(uri)), workingDir, nil
		}
		rootDir, _ := self.GetRootPath(setting.DockerEnvName)
		return filepath.Join(rootDir, composeRow.Name), workingDir, nil
	}

	// 扫描得到的任务名会转为小写，实际目录以 URI 为准。
	relativeDir := path.Dir(uri)
	for _, file := range setting.Uri {
		file = function.PathSeparatorToSlash(file)
		if !filepath.IsLocal(file) {
			return "", "", fmt.Errorf("invalid compose URI %q", file)
		}
		if path.Dir(file) != relativeDir {
			return "", "", errors.New("compose files must share a directory")
		}
	}
	rootDir, hostDir := self.GetRootPath(setting.DockerEnvName)
	storageDir = filepath.Join(rootDir, filepath.FromSlash(relativeDir))
	if hostDir == "" {
		return storageDir, storageDir, nil
	}
	return storageDir, path.Join(hostDir, relativeDir), nil
}

func (self ComposeDir) SyncStoreDir(store accessor.ComposeStoreOption, storageDir string, option sourcesync.DirOption) (err error) {
	shop, err := (commonlogic.Store{}).NewByName(store.Name)
	if store.AppVersion == "" && errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	app, err := shop.GetApp(store.AppName)
	if err != nil {
		if store.AppVersion == "" && errors.Is(err, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)) {
			return nil
		}
		return err
	}
	if store.Type != app.Source.Setting.Type || store.Url != app.Source.Setting.Url {
		if store.AppVersion == "" {
			return nil
		}
		return function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
	}
	version, err := app.GetVersion(store.AppVersion)
	if err != nil {
		return err
	}
	task, err := commonlogic.NewStoreTask(version, commonlogic.StoreTaskOption{UseLocalTemplate: true})
	if err != nil {
		return err
	}
	info, err := os.Lstat(filepath.Join(task.SourceDir, task.ComposeFile))
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("invalid store compose template %q", task.ComposeFile)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	workspace, err := (storage.Local{}).CreateTempDir("")
	if err != nil {
		return err
	}
	syncService, err := sourcesync.New(workspace)
	if err != nil {
		return errors.Join(err, os.Remove(workspace))
	}
	defer func() { err = errors.Join(err, syncService.Close()) }()
	// 表单保存的配置不从商店补写，也不能作为多余文件删除。
	option.SkipCopyEntryList = append(option.SkipCopyEntryList, define.ComposeProjectDeployOverrideFileName, define.ComposeDefaultEnvFileName)
	option.SkipRemoveEntryList = append(option.SkipRemoveEntryList, define.ComposeProjectDeployOverrideFileName, define.ComposeDefaultEnvFileName)
	// 模板主文件名可能与保存的 YAML 不同，不能额外引入第二份主文件。
	option.SkipCopyEntryList = append(option.SkipCopyEntryList, task.ComposeFile)
	option.DeleteExtra = option.DeleteExtra && !slices.Contains(option.SkipRemoveEntryList, ".")
	return syncService.ByDir(ctx, task.SourceDir, storageDir, option)
}

func (self ComposeDir) hostLinkPath(workingDir string) string {
	if hostDir, ok := function.WindowsPathToSlash(workingDir); ok {
		return filepath.Join("/mnt/host", strings.TrimPrefix(hostDir, "/"))
	}
	return function.SlashPathToSystem(workingDir)
}

// SyncHostDir aligns a host path with a directory visible to the panel.
func (self ComposeDir) SyncHostDir(storageDir, workingDir string) error {
	linkPath := self.hostLinkPath(workingDir)
	if filepath.Clean(storageDir) == filepath.Clean(linkPath) {
		return nil
	}
	if targetInfo, err := os.Stat(linkPath); err == nil && targetInfo.IsDir() {
		if sourceInfo, err := os.Stat(storageDir); err == nil && os.SameFile(sourceInfo, targetInfo) {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(linkPath), os.ModePerm); err != nil {
		return fmt.Errorf("prepare compose path %q: %w", linkPath, err)
	}
	if existing, err := os.Readlink(linkPath); err == nil {
		if filepath.Clean(existing) == filepath.Clean(storageDir) {
			return nil
		}
		return fmt.Errorf("compose path %q already links to %q", linkPath, existing)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("compose path %q already exists: %w", linkPath, err)
	}
	if err := os.Symlink(storageDir, linkPath); err != nil {
		return fmt.Errorf("link compose directory %q: %w", linkPath, err)
	}
	return nil
}

// SyncRemoteDir copies a panel Compose directory to the selected remote Docker filesystem.
func (self ComposeDir) SyncRemoteDir(dockerSdk *docker.Client, storageDir, workingDir string, option sourcesync.DirOption) (err error) {
	rootDir, hostDir := self.GetRootPath(dockerSdk.DockerEnv.GetComposeEnvName())
	taskPath, err := filepath.Rel(rootDir, storageDir)
	if err != nil {
		return err
	}
	if !filepath.IsLocal(taskPath) || option.DeleteExtra && taskPath == "." {
		return os.ErrPermission
	}
	option.DeleteExtra = option.DeleteExtra && !slices.Contains(option.SkipRemoveEntryList, ".")
	ctx, cancel := context.WithTimeout(dockerSdk.Ctx, 30*time.Minute)
	defer cancel()
	// 与 GetTaskPath 使用相同的映射。只有工作目录不在对应挂载位置时才访问宿主机。
	if hostDir == "" {
		hostDir = filepath.ToSlash(rootDir)
	}
	remoteDir := workingDir
	var fileSystem serviceafs.Fs
	if filepath.ToSlash(workingDir) == path.Join(hostDir, filepath.ToSlash(taskPath)) {
		remoteDir = path.Join("/", filepath.Base(rootDir), filepath.ToSlash(taskPath))
		fileSystem, err = (commonlogic.Explorer{}).Afs(ctx,
			commonlogic.ExplorerMountPoint(commonlogic.ExplorerMountTypeContainer+":"+factor.ExplorerName), dockerSdk,
		)
	} else {
		if !path.IsAbs(workingDir) || path.Clean(workingDir) != workingDir || workingDir == "/" {
			return fmt.Errorf("invalid remote compose target %q", workingDir)
		}
		var hostExplorerName string
		hostExplorerName, err = factor.NewExplorerHost(dockerSdk, factor.HostCreateOption{})
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, factor.Destroy(dockerSdk, hostExplorerName)) }()
		fileSystem, err = dockerfs.New(
			dockerfs.WithDockerSdk(dockerSdk),
			dockerfs.WithProxyContainer(hostExplorerName),
			dockerfs.WithRoot(factor.HostExplorerMountPath),
		)
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, fileSystem.Destroy()) }()
	workspace, err := (storage.Local{}).CreateTempDir("")
	if err != nil {
		return err
	}
	syncService, err := sourcesync.New(workspace)
	if err != nil {
		return errors.Join(err, os.Remove(workspace))
	}
	defer func() { err = errors.Join(err, syncService.Close()) }()
	option.TargetFs = fileSystem
	return syncService.ByDir(ctx, storageDir, remoteDir, option)
}

func (self ComposeDir) getDeletePath(composeRow *entity.Compose) (composePath, targetPath, workingDir string, err error) {
	setting := composeRow.Setting
	composePath, _ = self.GetRootPath(setting.DockerEnvName)
	if setting.Type == accessor.ComposeTypeOutPath && (!setting.IsDelegate() || len(setting.Uri) == 0) {
		// 外部原目录不属于面板，只清理面板下的同名目录。
		targetPath = composeRow.Name
	} else {
		var storageDir string
		storageDir, workingDir, err = self.GetTaskPath(composeRow)
		if err != nil {
			return "", "", "", function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
		}
		targetPath, err = filepath.Rel(composePath, storageDir)
	}
	if err != nil || filepath.Clean(targetPath) == "." || !filepath.IsLocal(targetPath) {
		return "", "", "", function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
	}
	return composePath, targetPath, workingDir, nil
}

func (self ComposeDir) Delete(dockerSdk *docker.Client, composeRow *entity.Compose) error {
	composePath, targetPath, workingDir, err := self.getDeletePath(composeRow)
	if err != nil {
		return err
	}
	var cleanupErr error
	if composeRow.ID > 0 && function.IsRunInDocker() && workingDir != "" {
		if err := self.deleteHostLink(filepath.Join(composePath, targetPath), workingDir); err != nil {
			cleanupErr = fmt.Errorf("remove compose host link: %w", err)
		}
	}
	if composeRow.ID > 0 && dockerSdk.DockerEnv.IsRemote() && composeRow.Setting.Type != accessor.ComposeTypeOutPath {
		targetDir := path.Join("/", filepath.Base(composePath), filepath.ToSlash(targetPath))
		if err := self.deleteRemoteDir(dockerSdk, targetDir); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("remove remote compose directory: %w", err))
		}
	}
	composeRoot, err := os.OpenRoot(composePath)
	if errors.Is(err, os.ErrNotExist) {
		return cleanupErr
	}
	if err != nil {
		return errors.Join(cleanupErr, err)
	}
	defer composeRoot.Close()
	return errors.Join(cleanupErr, composeRoot.RemoveAll(targetPath))
}

func (self ComposeDir) deleteHostLink(sourceDir, workingDir string) error {
	linkPath := self.hostLinkPath(workingDir)
	if filepath.Clean(linkPath) == sourceDir {
		return nil
	}
	info, err := os.Lstat(linkPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return nil
	}
	linkDir, err := os.Readlink(linkPath)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(linkDir) {
		linkDir = filepath.Join(filepath.Dir(linkPath), linkDir)
	}
	if filepath.Clean(linkDir) != sourceDir {
		return function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
	}
	if err = os.Remove(linkPath); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (self ComposeDir) deleteRemoteDir(dockerSdk *docker.Client, targetDir string) error {
	fileSystem, err := (commonlogic.Explorer{}).Afs(context.Background(),
		commonlogic.ExplorerMountPoint(commonlogic.ExplorerMountTypeContainer+":"+factor.ExplorerName), dockerSdk,
	)
	if err != nil {
		return err
	}
	defer fileSystem.Destroy()
	if err = fileSystem.RemoveAll(targetDir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
