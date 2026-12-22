package sync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/containerd/errdefs"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/fs/afs"
	"github.com/donknap/dpanel/common/service/fs/hostfs"
)

func (option DirOption) skipCopyEntry(name string) bool {
	return slices.ContainsFunc(option.SkipCopyEntryList, func(entry string) bool { return strings.EqualFold(entry, name) })
}

func (option DirOption) skipRemoveEntry(name string) bool {
	return slices.ContainsFunc(option.SkipRemoveEntryList, func(entry string) bool { return strings.EqualFold(entry, name) })
}

// ByDir 将本地目录的内容写入目标，目标文件系统使用其自身的绝对路径。
func (self *Sync) ByDir(ctx context.Context, source, target string, option DirOption) (err error) {
	if source == "" || target == "" || option.Truncate && option.DeleteExtra {
		return os.ErrInvalid
	}
	if option.SkipExistingFile && (option.Truncate || option.DeleteExtra || option.TargetFs != nil) {
		return os.ErrInvalid
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	source, err = filepath.Abs(source)
	if err != nil {
		return err
	}
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return os.ErrPermission
	}
	source, err = filepath.EvalSymlinks(source)
	if err != nil {
		return err
	}
	workspace, err := filepath.EvalSymlinks(self.root.Name())
	if err != nil {
		return err
	}
	// 暂存目录不能落入待复制的源树。
	if rel, err := filepath.Rel(source, workspace); err == nil && filepath.IsLocal(rel) {
		return os.ErrPermission
	}
	if option.TargetFs == nil {
		if filepath.Clean(target) != target || !filepath.IsAbs(target) && !filepath.IsLocal(target) || target == "." {
			return os.ErrPermission
		}
		target, err = filepath.Abs(target)
		if err != nil {
			return err
		}
		if filepath.Dir(target) == target {
			return os.ErrPermission
		}
		if err = os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		parent, err := filepath.EvalSymlinks(filepath.Dir(target))
		if err != nil {
			return err
		}
		target = filepath.Join(parent, filepath.Base(target))
		for _, dir := range []string{source, workspace} {
			if rel, err := filepath.Rel(dir, target); err == nil && filepath.IsLocal(rel) {
				return fmt.Errorf("sync target overlaps %q", dir)
			}
			if rel, err := filepath.Rel(target, dir); err == nil && filepath.IsLocal(rel) {
				return fmt.Errorf("sync target overlaps %q", dir)
			}
		}
		if !option.Truncate && !option.DeleteExtra {
			mode := function.CopyModeOverwrite
			if option.SkipExistingFile {
				mode = function.CopyModeSkip
			}
			_, err = function.CopyDir(target, source, function.CopyDirOption{
				Mode:            mode,
				IgnoreEntryList: option.SkipCopyEntryList,
			})
			return err
		}
		option.TargetFs, err = hostfs.New(hostfs.WithRoot(parent))
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, option.TargetFs.Destroy()) }()
		target = "/" + filepath.Base(target)
	}
	if !path.IsAbs(target) || path.Clean(target) != target || target == "/" || strings.Contains(target, `\`) {
		return os.ErrPermission
	}
	current := "/"
	for _, name := range strings.Split(strings.TrimPrefix(target, "/"), "/") {
		current = path.Join(current, name)
		info, _, err := option.TargetFs.LstatIfPossible(current)
		if errors.Is(err, os.ErrNotExist) || errdefs.IsNotFound(err) {
			break
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return os.ErrPermission
		}
	}
	sourceList, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	fileList := make([]afs.TransferFile, 0, len(sourceList))
	for _, entry := range sourceList {
		if option.skipCopyEntry(entry.Name()) {
			continue
		}
		if strings.Contains(entry.Name(), `\`) {
			return os.ErrPermission
		}
		fileList = append(fileList, afs.TransferFile{Source: filepath.Join(source, entry.Name()), Target: "/" + entry.Name()})
	}
	var stage string
	if option.Truncate || option.DeleteExtra {
		// 远端可能与面板共享存储。先完整读取源目录，避免清理或覆盖目标时失去源内容。
		stage, err = os.MkdirTemp(workspace, "snapshot-*")
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, self.root.RemoveAll(filepath.Base(stage))) }()
		snapshot, err := hostfs.New(hostfs.WithRoot(stage))
		if err != nil {
			return err
		}
		if err = errors.Join(snapshot.Import(fileList), snapshot.Destroy()); err != nil {
			return err
		}
		for i := range fileList {
			fileList[i].Source = filepath.Join(stage, filepath.Base(fileList[i].Source))
		}
	}
	for i := range fileList {
		fileList[i].Target = path.Join(target, fileList[i].Target)
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = option.TargetFs.MkdirAll(target, 0755); err != nil {
		return err
	}
	if option.Truncate || option.DeleteExtra {
		// 快照不含跳过复制的入口，一级名称仍以原始源目录为准。
		if err = option.cleanTarget(ctx, stage, target, sourceList); err != nil {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return option.TargetFs.Import(fileList)
}

func (option DirOption) cleanTarget(ctx context.Context, source, target string, sourceList []os.DirEntry) error {
	entryList, err := option.TargetFs.ReadDir(target)
	if err != nil {
		return err
	}
	for _, entry := range entryList {
		name := entry.Name()
		if option.skipRemoveEntry(name) && entry.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("cannot skip removal of symbolic link %q", name)
		}
		if name == "" || name == "." || name == ".." || path.Base(name) != name || strings.Contains(name, `\`) {
			return os.ErrPermission
		}
	}
	var sourceMap map[string]os.DirEntry
	if option.DeleteExtra {
		sourceMap = make(map[string]os.DirEntry, len(sourceList))
		for _, entry := range sourceList {
			sourceMap[entry.Name()] = entry
		}
	}
	for _, entry := range entryList {
		if err = ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		if option.skipRemoveEntry(name) {
			continue
		}
		targetPath := path.Join(target, name)
		sourceEntry, ok := sourceMap[name]
		if option.Truncate || !ok {
			if err = option.TargetFs.RemoveAll(targetPath); err != nil {
				return err
			}
			continue
		}
		if !entry.IsDir() || entry.Mode()&os.ModeSymlink != 0 || !sourceEntry.IsDir() || option.skipCopyEntry(name) {
			continue
		}
		sourcePath := filepath.Join(source, name)
		childList, err := os.ReadDir(sourcePath)
		if err != nil {
			return err
		}
		// 排除规则只匹配同步根目录的一级入口。
		childOption := DirOption{TargetFs: option.TargetFs, DeleteExtra: true}
		if err = childOption.cleanTarget(ctx, sourcePath, targetPath, childList); err != nil {
			return err
		}
	}
	return nil
}
