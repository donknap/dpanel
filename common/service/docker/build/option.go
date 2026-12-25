package build

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/archive"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/docker/types"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/types/define"
	mobyarchive "github.com/moby/go-archive"
	"github.com/moby/patternmatcher/ignorefile"
)

type Option func(builder *Builder) error

func WithDockerFileContent(content []byte) Option {
	return func(self *Builder) error {
		if content == nil || len(content) == 0 {
			return nil
		}
		buf := new(bytes.Buffer)
		tarWriter := tar.NewWriter(buf)
		defer func() {
			_ = tarWriter.Close()
		}()
		if err := tarWriter.WriteHeader(&tar.Header{
			Name:    "Dockerfile",
			Size:    int64(len(content)),
			Mode:    int64(os.ModePerm),
			ModTime: time.Now(),
		}); err != nil {
			return err
		}
		if _, err := tarWriter.Write(content); err != nil {
			return err
		}
		self.buildContext = buf
		return nil
	}
}

func WithGitUrl(url string) Option {
	return func(self *Builder) error {
		if url == "" {
			return nil
		}
		self.imageBuildOption.RemoteContext = url
		return nil
	}
}

func WithDockerFilePath(path string) Option {
	return func(self *Builder) error {
		if path == "" {
			path = "Dockerfile"
		}
		self.imageBuildOption.Dockerfile = path
		return nil
	}
}

func WithPath(path string) Option {
	return func(self *Builder) error {
		if path == "" {
			return errors.New("build directory is required")
		}
		dockerfile := strings.TrimPrefix(self.imageBuildOption.Dockerfile, "/")
		if !filepath.IsLocal(dockerfile) {
			return fmt.Errorf("invalid Dockerfile path %q", self.imageBuildOption.Dockerfile)
		}
		// TarWithOptions 使用 Lstat，先解析作为构建根目录的符号链接。
		path, err := filepath.EvalSymlinks(path)
		if err != nil {
			return err
		}
		root, err := os.OpenRoot(path)
		if err != nil {
			return err
		}
		defer root.Close()

		dockerfile = filepath.ToSlash(filepath.Clean(dockerfile))
		var excludes []string
		if info, err := root.Stat(".dockerignore"); err == nil {
			if !info.Mode().IsRegular() {
				return errors.New(".dockerignore is not a regular file")
			}
			ignore, err := root.Open(".dockerignore")
			if err != nil {
				return err
			}
			excludes, err = ignorefile.ReadAll(ignore)
			if err = errors.Join(err, ignore.Close()); err != nil {
				return err
			}
			// 即使被忽略，Docker 也需要先读取这两个构建文件。
			excludes = append(excludes, "!.dockerignore", "!"+dockerfile)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		stream, err := mobyarchive.TarWithOptions(path, &mobyarchive.TarOptions{
			ExcludePatterns: excludes,
			ChownOpts:       &mobyarchive.ChownOpts{UID: 0, GID: 0},
		})
		if err != nil {
			return err
		}
		self.imageBuildOption.Dockerfile = dockerfile
		self.buildContext = stream
		cleanupResult := make(chan error, 1)
		self.cleanupResults = append(self.cleanupResults, cleanupResult)
		ctx := self.ctx
		go func() {
			select {
			case <-ctx.Done():
			case <-self.closed:
			}
			cleanupResult <- stream.Close()
		}()
		return nil
	}
}

func WithTag(name ...string) Option {
	return func(self *Builder) error {
		if name == nil || len(name) == 0 {
			return define.ErrorImageTagEmpty
		}
		self.imageBuildOption.Tags = append(self.imageBuildOption.Tags, name...)
		return nil
	}
}

func WithPlatform(item *types.ImagePlatform) Option {
	return func(self *Builder) error {
		if item == nil || item.Arch == "" || item.Type == "" {
			return nil
		}
		self.imageBuildOption.Platform = item.Type
		self.imageBuildOption.BuildArgs["TARGETARCH"] = function.Ptr(item.Arch)
		return nil
	}
}

func WithZipFilePath(trimPath string, path string) Option {
	return func(self *Builder) error {
		if path == "" {
			return nil
		}
		tempDir, err := storage.Local{}.CreateTempDir("")
		if err != nil {
			return err
		}
		tarPath := filepath.Join(tempDir, "context.tar")
		if err = archive.ZipToTar(self.ctx, path, tarPath, archive.Option{Root: trimPath}); err != nil {
			_ = os.RemoveAll(tempDir)
			return err
		}
		contextFile, err := os.Open(tarPath)
		if err != nil {
			_ = os.RemoveAll(tempDir)
			return err
		}
		cleanupResult := make(chan error, 1)
		self.cleanupResults = append(self.cleanupResults, cleanupResult)
		self.buildContext = contextFile
		ctx := self.ctx
		go func() {
			select {
			case <-ctx.Done():
			case <-self.closed:
			}
			cleanupResult <- errors.Join(contextFile.Close(), os.RemoveAll(tempDir))
		}()
		return nil
	}
}

func WithSdk(sdk *docker.Client) Option {
	return func(self *Builder) error {
		self.sdk = sdk
		return nil
	}
}

func WithContext(ctx context.Context) Option {
	return func(self *Builder) error {
		self.ctx = ctx
		return nil
	}
}

func WithArgs(args ...types.EnvItem) Option {
	return func(self *Builder) error {
		self.imageBuildOption.BuildArgs = make(map[string]*string)
		for _, arg := range args {
			self.imageBuildOption.BuildArgs[arg.Name] = &arg.Value
		}
		return nil
	}
}

func WithPull(pull bool) Option {
	return func(self *Builder) error {
		self.imageBuildOption.PullParent = pull
		return nil
	}
}

func WithLabels(labels ...types.EnvItem) Option {
	return func(self *Builder) error {
		for _, label := range labels {
			self.imageBuildOption.Labels[label.Name] = label.Value
		}
		return nil
	}
}
