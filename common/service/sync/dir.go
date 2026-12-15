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

func (option DirOption) ignoreEntry(name string) bool {
	return slices.ContainsFunc(option.IgnoreEntryList, func(entry string) bool { return strings.EqualFold(entry, name) })
}

// ByDir 将本地目录的内容写入目标，目标文件系统使用其自身的绝对路径。
func (self *Sync) ByDir(ctx context.Context, source, target string, option DirOption) (err error) {
	if source == "" || target == "" {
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
	targetFs := option.TargetFs
	if targetFs == nil {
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
		if !option.Force {
			// 同名文件先完整写入再替换，避免写入失败截断原文件。
			_, err = function.CopyDir(target, source, function.CopyDirOption{Mode: function.CopyModeOverwrite, IgnoreEntryList: option.IgnoreEntryList})
			return err
		}
		targetFs, err = hostfs.New(hostfs.WithRoot(parent))
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, targetFs.Destroy()) }()
		target = "/" + filepath.Base(target)
	}
	if !path.IsAbs(target) || path.Clean(target) != target || target == "/" || strings.Contains(target, `\`) {
		return os.ErrPermission
	}
	current := "/"
	for _, name := range strings.Split(strings.TrimPrefix(target, "/"), "/") {
		current = path.Join(current, name)
		info, _, err := targetFs.LstatIfPossible(current)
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
		if option.ignoreEntry(entry.Name()) {
			continue
		}
		if strings.Contains(entry.Name(), `\`) {
			return os.ErrPermission
		}
		fileList = append(fileList, afs.TransferFile{Source: filepath.Join(source, entry.Name()), Target: "/" + entry.Name()})
	}
	if option.Force {
		// 远端可能与面板共享存储。先完整读取非保护项，避免清理目标同时失去源内容。
		var stage string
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
	if err = targetFs.MkdirAll(target, 0755); err != nil {
		return err
	}
	if option.Force {
		entryList, err := targetFs.ReadDir(target)
		if err != nil {
			return err
		}
		for _, entry := range entryList {
			name := entry.Name()
			if option.ignoreEntry(name) && entry.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("cannot protect symbolic link %q", name)
			}
			if name == "" || name == "." || name == ".." || path.Base(name) != name || strings.Contains(name, `\`) {
				return os.ErrPermission
			}
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		for _, entry := range entryList {
			if option.ignoreEntry(entry.Name()) {
				continue
			}
			if err = targetFs.RemoveAll(path.Join(target, entry.Name())); err != nil {
				return err
			}
		}
	}
	return targetFs.Import(fileList)
}
