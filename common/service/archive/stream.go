package archive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"path"
	"strings"

	"github.com/mholt/archives"
)

// EntryTree checks type conflicts when several archives are extracted together.
// Later archives may replace a file at the same path.
type EntryTree map[string]bool

func (entries EntryTree) Add(name string, isDir bool) error {
	if directory, exists := entries[name]; exists {
		if directory != isDir {
			return fmt.Errorf("archive target %q changes file type", name)
		}
		return nil
	}
	for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
		if directory, exists := entries[parent]; exists && !directory {
			return fmt.Errorf("archive target %q has a non-directory parent", name)
		}
	}
	if !isDir {
		prefix := name + "/"
		for existingName := range entries {
			if strings.HasPrefix(existingName, prefix) {
				return fmt.Errorf("archive file %q is a parent of another entry", name)
			}
		}
	}
	entries[name] = isDir
	return nil
}

type Entry struct {
	Path  string
	Size  int64
	IsDir bool
}

type ReadOption struct {
	// MaxEntryCount 限制扫描的条目数，零值使用 10000。
	MaxEntryCount int
	// MaxBytes 在列表中限制声明的解压总大小（默认不限），在单文件读取时限制内容大小（默认 16 MiB）。
	MaxBytes int64
}

func readOption(optionList []ReadOption) (ReadOption, error) {
	var option ReadOption
	if len(optionList) > 1 {
		return option, errors.New("expected at most one archive read option")
	}
	if len(optionList) == 1 {
		option = optionList[0]
	}
	if option.MaxEntryCount < 0 || option.MaxBytes < 0 || option.MaxBytes == math.MaxInt64 {
		return option, errors.New("invalid archive read limit")
	}
	if option.MaxEntryCount == 0 {
		option.MaxEntryCount = 10000
	}
	return option, nil
}

// ReadList 只收集条目元数据。流式格式仍需顺序扫描，ZIP 不打开普通文件的内容。
func ReadList(source io.ReadSeeker, optionList ...ReadOption) ([]Entry, error) {
	option, err := readOption(optionList)
	if err != nil {
		return nil, err
	}
	list := make([]Entry, 0)
	remaining := option.MaxBytes
	err = walkArchive(source, option.MaxEntryCount, func(name string, info archives.FileInfo) error {
		if info.Size() < 0 {
			return fmt.Errorf("invalid size for archive entry %q", name)
		}
		if option.MaxBytes > 0 {
			if info.Size() > remaining {
				return fmt.Errorf("uncompressed archive exceeds %d bytes", option.MaxBytes)
			}
			remaining -= info.Size()
		}
		list = append(list, Entry{Path: name, Size: info.Size(), IsDir: info.IsDir()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return list, nil
}

// ReadFile 按包内路径读取首个匹配的普通文件，不解压到磁盘，也不检查后续条目。
func ReadFile(source io.ReadSeeker, name string, optionList ...ReadOption) ([]byte, error) {
	name, err := normalizeArchivePath(name)
	if err != nil {
		return nil, err
	}
	option, err := readOption(optionList)
	if err != nil {
		return nil, err
	}
	if option.MaxBytes == 0 {
		option.MaxBytes = 16 << 20
	}
	var content []byte
	err = walkArchive(source, option.MaxEntryCount, func(entryPath string, info archives.FileInfo) error {
		if entryPath != name {
			return nil
		}
		if info.IsDir() {
			return fmt.Errorf("archive entry %q is a directory", name)
		}
		if info.Size() < 0 || info.Size() > option.MaxBytes {
			return fmt.Errorf("invalid size for archive file %q (maximum %d bytes)", name, option.MaxBytes)
		}
		reader, err := info.Open()
		if err != nil {
			return err
		}
		content, err = io.ReadAll(io.LimitReader(reader, option.MaxBytes+1))
		if err = errors.Join(err, reader.Close()); err != nil {
			return err
		}
		if int64(len(content)) > option.MaxBytes {
			return fmt.Errorf("archive file %q exceeds %d bytes", name, option.MaxBytes)
		}
		return fs.SkipAll
	})
	if err != nil {
		return nil, err
	}
	if content == nil {
		return nil, fmt.Errorf("archive file %q: %w", name, fs.ErrNotExist)
	}
	return content, nil
}

func walkArchive(source io.ReadSeeker, maxEntryCount int, handle func(string, archives.FileInfo) error) error {
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind archive: %w", err)
	}
	format, err := detectFormat(source)
	if err != nil {
		return fmt.Errorf("identify archive format: %w", err)
	}
	manifest := make(map[string]bool)
	err = format.extractor.Extract(context.Background(), source, func(_ context.Context, info archives.FileInfo) error {
		name, err := validateArchiveEntry(info)
		if err != nil {
			return err
		}
		if name == "" {
			return nil
		}
		if maxEntryCount > 0 && len(manifest) >= maxEntryCount {
			return fmt.Errorf("archive exceeds %d entries", maxEntryCount)
		}
		if err = addManifestEntry(manifest, name, info.IsDir()); err != nil {
			return err
		}
		return handle(name, info)
	})
	if err != nil {
		return fmt.Errorf("read archive: %w", err)
	}
	return nil
}

// ReadEntries reads validated regular files and directories from a seekable archive.
// The content reader is valid only for the duration of the callback.
func ReadEntries(source io.ReadSeeker, handle func(string, archives.FileInfo, io.Reader) error) error {
	return walkArchive(source, 0, func(name string, info archives.FileInfo) error {
		if info.IsDir() {
			return handle(name, info, nil)
		}
		reader, err := info.Open()
		if err != nil {
			return err
		}
		if err = handle(name, info, reader); err != nil {
			_ = reader.Close()
			return err
		}
		_, err = io.Copy(io.Discard, reader)
		return errors.Join(err, reader.Close())
	})
}
