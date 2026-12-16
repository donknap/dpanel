package sync

import (
	"time"

	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/fs/afs"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

type DirOption struct {
	// TargetFs 为空时使用本地路径；外部传入的文件系统由调用方释放。
	TargetFs afs.Fs
	// DeleteExtra 在导入前递归删除目标中源目录没有的条目，不回滚已经执行的删除。
	DeleteExtra bool
	// SkipExistingFile 仅用于本地目录合并，跳过目标中已有的同名普通文件，默认覆盖。
	SkipExistingFile bool
	// SkipCopyEntryList 不复制源目录中的指定一级入口，不影响目标清理。
	SkipCopyEntryList []string
	// SkipRemoveEntryList 删除时跳过的目标一级入口及其子树，不影响复制和覆盖。
	SkipRemoveEntryList []string
}

type GitOption struct {
	DirOption
	RemoveGit bool
	MaxBytes  int64
}

type ZipOption struct {
	DirOption
	Root      string
	StripRoot bool
}

type OciOption struct {
	DirOption
	Platform       v1.Platform
	ExpectedLabels map[string]string
	DockerClient   *docker.Client
}

type UrlOption struct {
	// Timeout 和 MaxBytes 为零时分别使用 30 分钟和 20 GiB，负值无效。
	Timeout             time.Duration
	MaxBytes            int64
	RequireExistingFile bool
}
