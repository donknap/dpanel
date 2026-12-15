package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/dao"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/docker/types"
	"github.com/donknap/dpanel/common/service/storage"
	sourcesync "github.com/donknap/dpanel/common/service/sync"
	"github.com/donknap/dpanel/common/types/define"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"gopkg.in/yaml.v3"
)

type DPanel struct{ source }

type dpanelManifest struct {
	Version string `yaml:"version"`
	Plugin  struct {
		Name        string            `yaml:"name"`
		Version     string            `yaml:"version"`
		Title       map[string]string `yaml:"title"`
		TagList     []string          `yaml:"tags"`
		DefaultLang string            `yaml:"defaultLang"`
		Package     struct {
			Prebuild bool `yaml:"prebuild"`
		} `yaml:"package"`
		Bootstrap   string            `yaml:"bootstrap"`
		Logo        string            `yaml:"logo"`
		Description map[string]string `yaml:"description"`
		Readme      map[string]string `yaml:"readme"`
	} `yaml:"plugin"`
	Form []struct {
		Span        *int      `yaml:"span"`
		Label       yaml.Node `yaml:"label"`
		Description yaml.Node `yaml:"description"`
		OptionList  []struct {
			Label string `yaml:"label"`
			Value string `yaml:"value"`
		} `yaml:"values"`
		Property map[string]string `yaml:",inline"`
	} `yaml:"form"`
	Entry []accessor.StoreAppEntryItem `yaml:"view"`
}

func (self DPanel) Sync(ctx context.Context, sourceURL string) ([]accessor.StoreAppDetail, error) {
	storeRow := self.row
	if sourceURL == "" {
		return nil, os.ErrPermission
	}
	storeRootPath := function.SafePathJoin(storage.Local{}.GetStorePath(), storeRow.Name)
	appList := make([]accessor.StoreAppDetail, 0)
	var err error
	if err = os.MkdirAll(storage.Local{}.GetStorePath(), 0755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(self.tempPath, 0700); err != nil {
		return nil, err
	}
	stageRoot, err := os.MkdirTemp(self.tempPath, ".sync-*")
	if err != nil {
		return nil, err
	}
	defer func() {
		if stageRoot != "" {
			if err := os.RemoveAll(stageRoot); err != nil {
				slog.Warn("remove store sync temporary directory", "error", err)
			}
		}
	}()
	workspace, err := (storage.Local{}).CreateTempDir("")
	if err != nil {
		return nil, err
	}
	syncService, err := sourcesync.New(workspace)
	if err != nil {
		return nil, errors.Join(err, os.Remove(workspace))
	}
	defer func() {
		if err := syncService.Close(); err != nil {
			slog.Warn("remove store sync workspace", "error", err)
		}
	}()
	stagePath := filepath.Join(stageRoot, storeRow.Name)
	if sourcesync.IsGit(sourceURL) {
		err = syncService.ByGit(ctx, sourceURL, stagePath, sourcesync.GitOption{
			MaxBytes: 100 << 20,
		})
	} else if sourceURL == define.StoreSystemPluginZipURL {
		err = syncService.ByZip(ctx, sourceURL, stagePath, sourcesync.ZipOption{})
	} else if sourcesync.IsOci(sourceURL) {
		// 镜像来源标签指向代码仓库，不是同步用的克隆或归档地址。
		repositoryURL, _, _ := strings.Cut(storeRow.Setting.Url, "#")
		repositoryURL = strings.TrimSuffix(repositoryURL, ".git")
		if storeRow.Setting.Url == define.StoreSystemPluginZipURL {
			repositoryURL = define.StoreSystemPluginRepositoryURL
		}
		err = syncService.ByOci(ctx, sourceURL, stagePath, sourcesync.OciOption{
			Platform:     v1.Platform{OS: "linux", Architecture: "amd64"},
			DockerClient: self.dockerClient,
			ExpectedLabels: map[string]string{
				"com.dpanel.plugin.source": repositoryURL,
				"com.dpanel.plugin.root":   "/",
			},
		})
	} else {
		return nil, fmt.Errorf("unsupported store source address")
	}
	if err != nil {
		return nil, err
	}
	candidate := self
	candidate.path = stagePath
	appList, err = candidate.GetList()
	if err != nil {
		return nil, err
	}
	if sourceURL == define.StoreSystemPluginBetaImage {
		// beta 商店只发布源码，不提供对应的预构建运行镜像。
		for _, app := range appList {
			for key, version := range app.Version {
				version.Prebuild = false
				app.Version[key] = version
			}
		}
	}
	if sourceURL == define.StoreSystemPluginZipURL && len(appList) == 0 {
		return nil, fmt.Errorf("plugin store ZIP contains no plugins")
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	storeSourceMutex.Lock()
	defer storeSourceMutex.Unlock()
	backupPath := filepath.Join(stageRoot, "previous")
	if err = os.Rename(storeRootPath, backupPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	previousAppList := storeRow.Setting.Apps
	previousTotal := storeRow.Setting.Total
	previousUpdatedAt := storeRow.Setting.UpdatedAt
	err = os.Rename(stagePath, storeRootPath)
	if err == nil {
		storeRow.Setting.Apps = appList
		storeRow.Setting.Total = len(appList)
		storeRow.Setting.UpdatedAt = time.Now().Unix()
		err = dao.Store.Save(storeRow)
	}
	if err != nil {
		storeRow.Setting.Apps = previousAppList
		storeRow.Setting.Total = previousTotal
		storeRow.Setting.UpdatedAt = previousUpdatedAt
		if restoreErr := os.Rename(storeRootPath, stagePath); restoreErr != nil && !errors.Is(restoreErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("store recovery directory %s: %w", stageRoot, restoreErr))
			stageRoot = ""
		} else if restoreErr := os.Rename(backupPath, storeRootPath); restoreErr != nil && !errors.Is(restoreErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("store recovery directory %s: %w", stageRoot, restoreErr))
			stageRoot = ""
		}
		return nil, err
	}
	return appList, nil
}

func (self DPanel) GetList() ([]accessor.StoreAppDetail, error) {
	storePath := self.path
	directoryList, err := os.ReadDir(storePath)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(storePath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	appList := make([]accessor.StoreAppDetail, 0)
	for _, directory := range directoryList {
		if !directory.IsDir() || !function.IsSafeString(directory.Name(), function.StringRuleName) {
			continue
		}
		appRoot, err := root.OpenRoot(directory.Name())
		if err != nil {
			return nil, err
		}
		app, err := self.readApp(appRoot, directory.Name())
		_ = appRoot.Close()
		if err != nil {
			return nil, fmt.Errorf("store app %s: %w", directory.Name(), err)
		}
		if app != nil {
			appList = append(appList, *app)
		}
	}
	return appList, nil
}

func (self DPanel) readApp(appRoot *os.Root, appName string) (*accessor.StoreAppDetail, error) {
	info, err := appRoot.Lstat("manifest.yaml")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return nil, errors.New("invalid manifest.yaml")
	}
	content, err := appRoot.ReadFile("manifest.yaml")
	if err != nil {
		return nil, err
	}
	var manifest dpanelManifest
	if err = yaml.Unmarshal(content, &manifest); err != nil {
		return nil, fmt.Errorf("manifest.yaml: %w", err)
	}
	plugin := manifest.Plugin
	if manifest.Version != "1.0" || plugin.Name != appName || plugin.Version == "" || plugin.Bootstrap != "compose" {
		return nil, errors.New("invalid plugin manifest")
	}
	if plugin.DefaultLang == "" {
		plugin.DefaultLang = "zh"
	}
	environment := make([]types.EnvItem, 0, len(manifest.Form))
	fieldNameMap := make(map[string]struct{}, len(manifest.Form))
	for index, field := range manifest.Form {
		fieldName := field.Property["name"]
		if strings.TrimSpace(fieldName) == "" || strings.ContainsAny(fieldName, "=\r\n\x00") {
			return nil, fmt.Errorf("form[%d]: invalid environment name", index)
		}
		if _, ok := fieldNameMap[fieldName]; ok {
			return nil, fmt.Errorf("form[%d]: duplicate field %q", index, fieldName)
		}
		fieldNameMap[fieldName] = struct{}{}
		item := types.EnvItem{
			Name:  fieldName,
			Span:  field.Span,
			Value: field.Property["default"],
			Rule:  types.NewEnvValueRule(field.Property, nil),
		}
		if field.Label.Kind == yaml.ScalarNode {
			item.Labels = map[string]string{plugin.DefaultLang: field.Label.Value}
		} else if field.Label.Kind != 0 {
			if err := field.Label.Decode(&item.Labels); err != nil {
				return nil, fmt.Errorf("form[%d].label: %w", index, err)
			}
		}
		if field.Description.Kind == yaml.ScalarNode && field.Description.ShortTag() != "!!null" {
			if field.Description.Value != "" {
				item.Description = map[string]string{plugin.DefaultLang: field.Description.Value}
			}
		} else if field.Description.Kind != 0 {
			if err := field.Description.Decode(&item.Description); err != nil {
				return nil, fmt.Errorf("form[%d].description: %w", index, err)
			}
		}
		if field.Property["type"] == "select" {
			for _, option := range field.OptionList {
				item.Rule.Option = append(item.Rule.Option, types.ValueItem{Name: option.Label, Value: option.Value})
			}
		}
		environment = append(environment, item)
	}
	for index, entry := range manifest.Entry {
		if len(entry.Title) == 0 || strings.TrimSpace(entry.Type) == "" || strings.TrimSpace(entry.Url) == "" {
			return nil, fmt.Errorf("view[%d]: missing title, type or entry", index)
		}
	}
	title := plugin.Title[plugin.DefaultLang]
	if title == "" {
		title = appName
	}
	info, err = appRoot.Lstat("docker-compose.yaml")
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > 1<<20 {
		return nil, errors.New("invalid docker-compose.yaml")
	}
	appPath := path.Join(self.row.Name, appName)
	// 清单的本地文件相对应用目录；静态文件路由使用相对商店根目录的路径。
	fileReference := func(scheme, fileName string) string {
		if !fs.ValidPath(fileName) || fileName == "." || strings.ContainsAny(fileName, `\:`) {
			slog.Warn("store app invalid display file path", "app", appName, "scheme", scheme)
			return ""
		}
		address := url.URL{Path: path.Join(appPath, fileName)}
		return scheme + address.EscapedPath()
	}
	if fileName, ok := strings.CutPrefix(plugin.Logo, "image://"); ok {
		plugin.Logo = fileReference("image://", fileName)
	}
	for lang, value := range plugin.Readme {
		if fileName, ok := strings.CutPrefix(value, "markdown-file://"); ok {
			plugin.Readme[lang] = fileReference("markdown-file://", fileName)
		}
	}
	app := &accessor.StoreAppDetail{
		Name:         appName,
		Title:        title,
		Titles:       plugin.Title,
		Tag:          plugin.TagList,
		Descriptions: plugin.Description,
		Contents:     plugin.Readme,
		Logo:         plugin.Logo,
		Version: map[string]accessor.StoreAppVersionItem{
			plugin.Version: {
				Name:        plugin.Version,
				Prebuild:    plugin.Package.Prebuild,
				Environment: environment,
				Entry:       manifest.Entry,
				ComposeFile: path.Join(appPath, "docker-compose.yaml"),
				Default:     true,
			},
		},
	}
	return app, nil
}
