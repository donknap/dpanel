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
	"regexp"
	"strconv"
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

var ErrPluginNameInvalid = errors.New("invalid plugin.name: expected prefix-name or prefix_name")
var LocalPluginNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*[-_][a-z0-9][a-z0-9-]*$`)

type dpanelStoreApp struct {
	Name      string `yaml:"name"`
	Bootstrap string `yaml:"bootstrap"`
	Prebuild  bool   `yaml:"prebuild"`
	RootDir   string `yaml:"-"`
}

type PluginManifest struct {
	Plugin struct {
		Name            string                 `yaml:"name"`
		Version         string                 `yaml:"version"`
		PanelMinVersion string                 `yaml:"panelMinVersion"`
		Cap             []accessor.StoreAppCap `yaml:"cap"`
		Title           map[string]string      `yaml:"title"`
		TagList         []string               `yaml:"tags"`
		Website         string                 `yaml:"website"`
		GitHub          string                 `yaml:"github"`
		Document        string                 `yaml:"document"`
		DefaultLang     string                 `yaml:"defaultLang"`
		Logo            string                 `yaml:"logo"`
		Description     map[string]string      `yaml:"description"`
		Readme          map[string]string      `yaml:"readme"`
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

func NewPluginManifest(content []byte) (*PluginManifest, error) {
	if len(content) == 0 {
		return nil, errors.New("empty or unreadable file")
	}
	var manifest PluginManifest
	if err := yaml.Unmarshal(content, &manifest); err != nil {
		return nil, err
	}
	if !LocalPluginNamePattern.MatchString(manifest.Plugin.Name) {
		return nil, ErrPluginNameInvalid
	}
	for index, item := range manifest.Plugin.Cap {
		if strings.TrimSpace(item.Name) == "" {
			return nil, fmt.Errorf("plugin.cap[%d]: missing name", index)
		}
		if item.Name == define.StoreAppCapSocket {
			if len(item.Service) == 0 {
				return nil, fmt.Errorf("plugin.cap[%d]: api.sock requires service", index)
			}
			for _, name := range item.Service {
				if !function.IsSafeString(name, function.StringRuleName) || name != strings.TrimSpace(name) {
					return nil, fmt.Errorf("plugin.cap[%d]: invalid service name", index)
				}
			}
		}
	}
	return &manifest, nil
}

func (self DPanel) Sync(ctx context.Context, sourceURL string) ([]accessor.StoreAppDetail, error) {
	if sourceURL == "" {
		return nil, os.ErrPermission
	}
	// 同一商店直接写入正式目录，不能让两次同步交叉清理和保存索引。
	syncLock := storage.NewMutex("store:sync:" + self.row.Name)
	syncLock.Lock()
	defer syncLock.Unlock()
	storeRow := *self.row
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
	dirOption := sourcesync.DirOption{Truncate: true}
	if storeRow.Name == define.StoreSystemPluginName {
		dirOption.SkipCopyEntryList = []string{"local"}
		dirOption.SkipRemoveEntryList = []string{"local"}
	}
	if sourcesync.IsGit(sourceURL) {
		err = syncService.ByGit(ctx, sourceURL, self.path, sourcesync.GitOption{
			DirOption: dirOption,
			RemoveGit: true,
			MaxBytes:  100 << 20,
		})
	} else if sourceURL == define.StoreSystemPluginZipURL {
		err = syncService.ByZip(ctx, sourceURL, self.path, sourcesync.ZipOption{DirOption: dirOption})
	} else if sourcesync.IsOci(sourceURL) {
		// 镜像来源标签指向代码仓库，不是同步用的克隆或归档地址。
		repositoryURL, _, _ := strings.Cut(storeRow.Setting.Url, "#")
		repositoryURL = strings.TrimSuffix(repositoryURL, ".git")
		if storeRow.Setting.Url == define.StoreSystemPluginZipURL {
			repositoryURL = define.StoreSystemPluginRepositoryURL
		}
		err = syncService.ByOci(ctx, sourceURL, self.path, sourcesync.OciOption{
			DirOption:    dirOption,
			Platform:     v1.Platform{OS: "linux", Architecture: "amd64"},
			DockerClient: self.dockerClient,
			ExpectedLabels: map[string]string{
				"com.dpanel.store.source": repositoryURL,
				"com.dpanel.store.root":   "/",
			},
		})
	} else {
		return nil, fmt.Errorf("unsupported store source address")
	}
	if err != nil {
		return nil, err
	}
	if storeRow.Name == define.StoreSystemPluginName {
		// 读取本地插件到保存索引期间，上传和删除不能改变目录内容。
		lock := storage.NewMutex(define.StoreSystemPluginName)
		lock.Lock()
		defer lock.Unlock()
	}
	appList, release, err := self.readStore()
	if err != nil {
		return nil, err
	}
	if release == "" {
		slog.Warn("manifest.yaml: missing repository.release", "name", storeRow.Name)
		release = storeRow.Setting.Release
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	// 保存失败后调用方会用同一条商店记录尝试下一个来源。
	setting := *storeRow.Setting
	setting.Apps = appList
	setting.Total = len(appList)
	setting.UpdatedAt = time.Now().Unix()
	setting.Release = release
	storeRow.Setting = &setting
	if err = dao.Store.Save(&storeRow); err != nil {
		return nil, err
	}
	self.row.Setting = storeRow.Setting
	return appList, nil
}

func (self DPanel) GetList() ([]accessor.StoreAppDetail, error) {
	appList, _, err := self.readStore()
	return appList, err
}

func (self DPanel) readStore() ([]accessor.StoreAppDetail, string, error) {
	root, err := os.OpenRoot(self.path)
	if err != nil {
		return nil, "", err
	}
	defer root.Close()
	info, err := root.Lstat("manifest.yaml")
	if err != nil {
		return nil, "", err
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return nil, "", errors.New("invalid repository manifest.yaml")
	}
	content, err := root.ReadFile("manifest.yaml")
	if err != nil {
		return nil, "", err
	}
	var manifest struct {
		Repository struct {
			Release string `yaml:"release"`
		} `yaml:"repository"`
		AppList []dpanelStoreApp `yaml:"apps"`
	}
	if err = yaml.Unmarshal(content, &manifest); err != nil {
		return nil, "", fmt.Errorf("manifest.yaml: %w", err)
	}
	if len(manifest.AppList) == 0 {
		return nil, "", errors.New("manifest.yaml: no store apps")
	}
	appList := make([]accessor.StoreAppDetail, 0, len(manifest.AppList))
	appNameMap := make(map[string]int, len(manifest.AppList))
	for index, item := range manifest.AppList {
		if !function.IsSafeString(item.Name, function.StringRuleName) || strings.TrimSpace(item.Name) != item.Name {
			return nil, "", fmt.Errorf("manifest.yaml: apps[%d]: invalid name", index)
		}
		if _, ok := appNameMap[item.Name]; ok {
			return nil, "", fmt.Errorf("manifest.yaml: duplicate app %q", item.Name)
		}
		appNameMap[item.Name] = index
		if item.Bootstrap != "" && item.Bootstrap != "compose" {
			return nil, "", fmt.Errorf("manifest.yaml: app %s: unsupported bootstrap %q", item.Name, item.Bootstrap)
		}
		app, err := self.readApp(root, item)
		if err != nil {
			return nil, "", fmt.Errorf("store app %s: %w", item.Name, err)
		}
		appList = append(appList, *app)
	}
	release := strings.TrimSpace(manifest.Repository.Release)
	if self.row.Name != define.StoreSystemPluginName {
		return appList, release, nil
	}

	info, err = root.Lstat("local")
	if errors.Is(err, os.ErrNotExist) {
		return appList, release, nil
	}
	if err != nil {
		return nil, "", err
	}
	if !info.IsDir() {
		return nil, "", os.ErrPermission
	}
	localRoot, err := root.OpenRoot("local")
	if err != nil {
		return nil, "", err
	}
	defer localRoot.Close()
	dirList, err := fs.ReadDir(localRoot.FS(), ".")
	if err != nil {
		return nil, "", err
	}
	for _, dir := range dirList {
		if !dir.IsDir() {
			continue
		}
		if !LocalPluginNamePattern.MatchString(dir.Name()) {
			slog.Warn("skip local plugin with invalid directory name", "name", dir.Name())
			continue
		}
		app, err := self.readApp(localRoot, dpanelStoreApp{Name: dir.Name(), RootDir: "local"})
		if err != nil {
			slog.Warn("skip invalid local plugin", "name", dir.Name(), "error", err)
			continue
		}
		app.Local = true
		if index, ok := appNameMap[app.Name]; ok {
			appList[index] = *app
		} else {
			appList = append(appList, *app)
		}
	}
	return appList, release, nil
}

func (self DPanel) readApp(root *os.Root, storeApp dpanelStoreApp) (*accessor.StoreAppDetail, error) {
	info, err := root.Lstat(storeApp.Name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("invalid store app directory")
	}
	appRoot, err := root.OpenRoot(storeApp.Name)
	if err != nil {
		return nil, err
	}
	defer appRoot.Close()
	info, err = appRoot.Lstat("manifest.yaml")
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
	manifest, err := NewPluginManifest(content)
	if err != nil {
		return nil, fmt.Errorf("manifest.yaml: %w", err)
	}
	plugin := manifest.Plugin
	// 自定义商店也能使用 DPanel 清单，但只有系统插件源可以声明面板能力。
	if self.row.Name != define.StoreSystemPluginName || self.row.Setting.Url != define.StoreSystemPluginZipURL {
		plugin.Cap = nil
	}
	if plugin.Name != storeApp.Name || plugin.Version == "" {
		return nil, errors.New("invalid plugin manifest name or version")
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
	entryNameMap := make(map[string]struct{}, len(manifest.Entry))
	for index := range manifest.Entry {
		entry := &manifest.Entry[index]
		if len(entry.Title) == 0 || strings.TrimSpace(entry.Type) == "" || strings.TrimSpace(entry.Url) == "" {
			return nil, fmt.Errorf("view[%d]: missing title, type or entry", index)
		}
		// 旧版直连入口没有名称，不参与面板代理路由。
		if entry.Name == "" && (strings.HasPrefix(entry.Url, "http://") || strings.HasPrefix(entry.Url, "https://")) {
			continue
		}
		if !function.IsSafeString(entry.Name, function.StringRuleName) || strings.TrimSpace(entry.Name) != entry.Name {
			return nil, fmt.Errorf("view[%d]: invalid name", index)
		}
		if _, ok := entryNameMap[entry.Name]; ok {
			return nil, fmt.Errorf("view[%d]: duplicate name %q", index, entry.Name)
		}
		entryNameMap[entry.Name] = struct{}{}

		// 清单借用主机名指定 Compose 服务。只有可代理的入口才写入服务名和容器内拨号地址。
		uri, err := url.Parse(entry.Url)
		if err != nil || uri.Hostname() == "" {
			continue
		}
		switch uri.Scheme {
		case "tcp":
			port, err := strconv.ParseUint(uri.Port(), 10, 16)
			if err != nil || port == 0 {
				continue
			}
			entry.Url = fmt.Sprintf("tcp://127.0.0.1:%d", port)
		case "unix":
			if !path.IsAbs(uri.Path) || uri.Path == "/" || path.Clean(uri.Path) != uri.Path || strings.ContainsAny(uri.Path, ",:!\\%$[]\x00\r\n") {
				continue
			}
			entry.Url = "unix://" + uri.Path
		default:
			continue
		}
		entry.Service = uri.Hostname()
	}
	title := plugin.Title[plugin.DefaultLang]
	if title == "" {
		title = plugin.Name
	}
	appPath := path.Join(self.row.Name, storeApp.RootDir, plugin.Name)
	// 清单的本地文件相对应用目录；静态文件路由使用相对商店根目录的路径。
	fileReference := func(scheme, fileName string) string {
		if !fs.ValidPath(fileName) || fileName == "." || strings.ContainsAny(fileName, `\:`) {
			slog.Warn("store app invalid display file path", "app", plugin.Name, "scheme", scheme)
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
		Name:         plugin.Name,
		Title:        title,
		Titles:       plugin.Title,
		Tag:          plugin.TagList,
		Website:      plugin.Website,
		GitHub:       plugin.GitHub,
		Document:     plugin.Document,
		Descriptions: plugin.Description,
		Contents:     plugin.Readme,
		Logo:         plugin.Logo,
		Version: map[string]accessor.StoreAppVersionItem{
			plugin.Version: {
				StoreAppRuntime: accessor.StoreAppRuntime{
					Entry: manifest.Entry,
					Cap:   plugin.Cap,
				},
				Name:            plugin.Version,
				PanelMinVersion: plugin.PanelMinVersion,
				Prebuild:        storeApp.Prebuild,
				Environment:     environment,
				ComposeFile:     path.Join(appPath, "docker-compose.yaml"),
				Default:         true,
			},
		},
	}
	return app, nil
}
