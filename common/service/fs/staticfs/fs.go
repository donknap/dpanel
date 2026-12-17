package staticfs

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/types/event"
	"github.com/we7coreteam/w7-rangine-go/v2/pkg/support/facade"
)

func NewStaticFs(asset fs.FS) http.FileSystem {
	tempDir := os.TempDir()
	cacheName := "dpanel_js_cache"
	if facade.GetConfig().GetString("app.env") == "debug" {
		tempDir = storage.Local{}.GetLocalTempDir()
		cacheName = "dpanel-temp-dpanel_js_cache"
	}

	cacheDir := filepath.Join(tempDir, cacheName)
	err := os.RemoveAll(cacheDir)
	if err == nil {
		err = os.MkdirAll(cacheDir, 0755)
	}
	if err == nil {
		return StaticFs{fs: http.FS(asset), cacheDir: cacheDir}
	}
	if errors.Is(err, fs.ErrPermission) {
		cacheDir, err = os.MkdirTemp(tempDir, cacheName+"_*")
	}
	if err != nil {
		slog.Warn("web asset cache unavailable", "error", err)
		return StaticFs{fs: http.FS(asset)}
	}
	if err := facade.Event.Subscribe(event.AppShutdown, func() {
		if err := os.RemoveAll(cacheDir); err != nil {
			slog.Warn("failed to remove web asset cache", "error", err)
		}
	}); err != nil {
		slog.Warn("failed to register web asset cache cleanup", "error", err)
	}
	return StaticFs{fs: http.FS(asset), cacheDir: cacheDir}
}

type StaticFs struct {
	fs       http.FileSystem
	cacheDir string
}

func (self StaticFs) Open(name string) (http.File, error) {
	if !strings.HasSuffix(name, ".js") && !strings.HasSuffix(name, ".css") {
		return self.fs.Open(name)
	}

	if self.cacheDir == "" {
		return nil, errors.New("web asset cache unavailable")
	}

	cachePath := filepath.Join(self.cacheDir, filepath.Clean(name))
	if cachedFile, err := os.Open(cachePath); err == nil {
		return cachedFile, nil
	}

	var content []byte

	origFile, err := self.fs.Open(name)

	if os.IsNotExist(err) || errors.Is(err, fs.ErrNotExist) {
		gzFile, err := self.fs.Open(name + ".gz")
		if err != nil {
			return nil, err
		}
		defer gzFile.Close()

		gzReader, err := gzip.NewReader(gzFile)
		if err != nil {
			return nil, err
		}
		defer gzReader.Close()

		content, err = io.ReadAll(gzReader)
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else {
		content, err = io.ReadAll(origFile)
		origFile.Close()
		if err != nil {
			return nil, err
		}
	}

	if facade.Config.GetString("system.baseurl") != "" {
		for _, v := range []string{
			"/dpanel/api", "/dpanel/ws",
			"/dpanel/ui", "/dpanel/static",
			"/dpanel/plugin/proxy",
		} {
			content = bytes.ReplaceAll(content, []byte(v), []byte(function.RouterUri(v)))
		}
	}

	_ = os.MkdirAll(filepath.Dir(cachePath), 0755)
	tempFile, err := os.CreateTemp(filepath.Dir(cachePath), "tmp_js_*")
	if err != nil {
		return nil, err
	}
	tempName := tempFile.Name()
	_, _ = tempFile.Write(content)
	tempFile.Close()

	_ = os.Rename(tempName, cachePath)

	return os.Open(cachePath)
}
