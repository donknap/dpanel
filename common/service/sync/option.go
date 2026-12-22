package sync

import (
	"time"

	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/fs/afs"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// DirOption 默认合并目录，不清理目标。Truncate 和 DeleteExtra 互斥，均在复制前清理，失败不回滚。
// 要完整保留目标中的某个一级目录，须同时将其列入 SkipRemoveEntryList 和 SkipCopyEntryList。
type DirOption struct {
	// TargetFs 为空时使用本地路径；外部传入的文件系统由调用方释放。
	TargetFs afs.Fs
	// Truncate 保留目标目录本身和 SkipRemoveEntryList 指定的条目，清空其余内容。
	// 清理时不比较源目录，同名条目也先删除，因此文件和目录可以互相替换。
	Truncate bool
	// DeleteExtra 跳过 SkipRemoveEntryList 指定的条目，递归删除目标中源目录没有的文件和目录。
	// 同名目录继续比较，同名文件留到复制时覆盖。文件与目录同名时不预先删除，复制可能失败。
	DeleteExtra bool
	// SkipExistingFile 仅用于本地目录合并，跳过同名普通文件，不能与 Truncate 或 DeleteExtra 同用。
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
