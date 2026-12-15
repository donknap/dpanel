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
	// Force 在导入前清理目标目录中的非保护项，不回滚已经执行的删除。
	Force bool
	// 忽略源和目标的一级入口，按名称不区分大小写匹配。
	IgnoreEntryList []string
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
