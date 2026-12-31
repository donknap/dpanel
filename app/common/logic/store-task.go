package logic

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/compose-spec/compose-go/v2/dotenv"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/errdefs"
	"github.com/donknap/dpanel/app/common/logic/store"
	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/entity"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/compose"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/docker/types"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/types/define"
)

type StoreTaskOption struct {
	UseLocalTemplate  bool
	ReadComposeDetail bool
	TaskName          string
	Username          string
	Environment       []types.EnvItem
}

type StoreTask struct {
	ComposeDetail *entity.Compose
	Yaml          [2]string
	ComposeFile   string
	SourceDir     string
}

func NewStoreTask(version *StoreAppVersion, option StoreTaskOption) (*StoreTask, error) {
	if version == nil || version.App == nil || version.App.Name == "" {
		return nil, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
	}
	if err := version.checkPanelVersion(); err != nil {
		return nil, err
	}
	app := version.App
	name := app.Name
	storeRow := app.Source
	if !option.UseLocalTemplate {
		source, err := store.New(storeRow, filepath.Join(storage.Local{}.GetStorePath(), ".temp"))
		if err != nil {
			return nil, err
		}
		if err := source.PreInstall(name, &version.VersionTemplate); err != nil {
			return nil, err
		}
	}
	composePath, _ := filepath.Rel(storeRow.Name, function.SlashPathToSystem(version.ComposeFile))
	task := &StoreTask{
		ComposeDetail: &entity.Compose{
			Title: app.Title,
			Setting: &accessor.ComposeSettingOption{
				Type: accessor.ComposeTypeStore,
				Store: &accessor.ComposeStoreOption{
					Type:       storeRow.Setting.Type,
					Name:       storeRow.Name,
					Url:        storeRow.Setting.Url,
					AppName:    name,
					AppVersion: version.VersionName,
					Runtime:    version.StoreAppRuntime,
				},
			},
		},
		ComposeFile: filepath.Base(composePath),
	}
	if len(version.Script) > 0 {
		task.ComposeDetail.Setting.Script = &compose.Script{
			Init:      function.PathSeparatorToSlash(version.Script["init.sh"]),
			Install:   function.PathSeparatorToSlash(version.Script["install.sh"]),
			Upgrade:   function.PathSeparatorToSlash(version.Script["upgrade.sh"]),
			Uninstall: function.PathSeparatorToSlash(version.Script["uninstall.sh"]),
		}
	}
	storeRoot, err := os.OpenRoot(storage.Local{}.GetStorePath())
	if err != nil {
		return nil, err
	}
	defer storeRoot.Close()
	root, err := storeRoot.OpenRoot(storeRow.Name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	appRoot, err := root.OpenRoot(filepath.Dir(composePath))
	if err != nil {
		return nil, err
	}
	defer func() { _ = appRoot.Close() }()
	task.SourceDir = appRoot.Name()
	if !option.ReadComposeDetail {
		return task, nil
	}
	for index, fileName := range []string{task.ComposeFile, define.ComposeProjectDeployOverrideFileName} {
		info, err := appRoot.Stat(fileName)
		if index == 1 && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, os.ErrPermission
		}
		content, err := appRoot.ReadFile(fileName)
		if err != nil {
			return nil, err
		}
		if index == 0 && len(content) == 0 {
			return nil, fmt.Errorf("store app %q version %q: empty compose YAML", name, version.VersionName)
		}
		task.Yaml[index] = string(content)
	}

	environment := append(make([]types.EnvItem, 0, len(option.Environment)), option.Environment...)
	// 提交时以界面中的变量为准，只有读取初值时才补充商店默认值和 .env。
	if option.Environment == nil {
		environment = append(environment, version.Environment...)
	}
	for index, item := range environment {
		if item.Rule != nil {
			rule := *item.Rule
			item.Rule = &rule
		}
		environment[index] = item
	}
	task.ComposeDetail.Setting.Environment = make([]types.EnvItem, 0, len(environment))
	envIndexMap := make(map[string]int, len(environment))
	for _, item := range environment {
		if index, ok := envIndexMap[item.Name]; ok {
			task.ComposeDetail.Setting.Environment[index] = item
		} else {
			envIndexMap[item.Name] = len(task.ComposeDetail.Setting.Environment)
			task.ComposeDetail.Setting.Environment = append(task.ComposeDetail.Setting.Environment, item)
		}
	}
	if option.Environment == nil {
		info, err := appRoot.Stat(define.ComposeDefaultEnvFileName)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err == nil {
			if !info.Mode().IsRegular() {
				return nil, os.ErrPermission
			}
			content, err := appRoot.ReadFile(define.ComposeDefaultEnvFileName)
			if err != nil {
				return nil, err
			}
			fileEnv, err := dotenv.UnmarshalWithLookup(string(content), nil)
			if err != nil {
				return nil, fmt.Errorf("parse store app .env: %w", err)
			}
			envNameList := make([]string, 0, len(fileEnv))
			for name := range fileEnv {
				envNameList = append(envNameList, name)
			}
			sort.Strings(envNameList)
			for _, name := range envNameList {
				if index, ok := envIndexMap[name]; ok {
					task.ComposeDetail.Setting.Environment[index].Value = fileEnv[name]
				} else {
					task.ComposeDetail.Setting.Environment = append(task.ComposeDetail.Setting.Environment, types.EnvItem{
						Name: name, Value: fileEnv[name],
						Rule: &types.EnvValueRule{Kind: types.EnvValueRuleInEnvFile},
					})
				}
			}
		}
	}
	setting := task.ComposeDetail.Setting
	if setting.IsPlugin() || len(setting.Store.Runtime.Cap) > 0 {
		setting.Environment = slices.DeleteFunc(setting.Environment, func(item types.EnvItem) bool {
			name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(item.Name), "export "))
			switch name {
			case define.StoreEnvAppID, define.StoreEnvAppSecret:
				return true
			case define.PluginEnvDataHost, define.PluginEnvDataVolume:
				return setting.IsPlugin()
			}
			return false
		})
	}
	valueReplaceTable := function.NewReplacerTable(compose.ValueReplaceTable...)
	valueReplaceTable = append(valueReplaceTable, func(value *string) {
		*value = function.StringReplaceAll(*value, compose.PlaceholderAppName, name)
		*value = function.StringReplaceAll(*value, compose.PlaceholderAppVersion, version.VersionName)
		*value = function.StringReplaceAll(*value, compose.PlaceholderCurrentUsername, option.Username)
	})
	task.ComposeDetail.Name = option.TaskName
	function.Placeholder(&task.ComposeDetail.Name, valueReplaceTable...)
	if option.Environment != nil {
		valueReplaceTable = nil
	}
	valueReplaceTable = append(valueReplaceTable, func(value *string) {
		if task.ComposeDetail.Name != "" {
			*value = function.StringReplaceAll(*value, compose.PlaceholderAppTaskName, task.ComposeDetail.Name)
		}
	})
	for index, item := range task.ComposeDetail.Setting.Environment {
		if option.Environment == nil {
			if strings.Contains(item.Value, compose.PlaceholderXkStoragePath) && item.Rule == nil {
				item.Rule = &types.EnvValueRule{}
			}
			function.Placeholder(&item, compose.EnvItemReplaceTable...)
		}
		function.Placeholder(&item.Value, valueReplaceTable...)
		task.ComposeDetail.Setting.Environment[index] = item
	}
	return task, nil
}

func (task *StoreTask) Install(dockerSdk *docker.Client, targetPath string) error {
	if name, ok := map[string]string{
		define.StoreTypeOnePanel:      define.StoreTypeOnePanelNetwork,
		define.StoreTypeOnePanelLocal: define.StoreTypeOnePanelNetwork,
		define.StoreTypeBaoTa:         define.StoreTypeBaoTaNetwork,
	}[task.ComposeDetail.Setting.Store.Type]; ok {
		if _, err := dockerSdk.Client.NetworkInspect(dockerSdk.Ctx, name, network.InspectOptions{}); err != nil {
			if errdefs.IsNotFound(err) {
				_, err = dockerSdk.Client.NetworkCreate(dockerSdk.Ctx, name, network.CreateOptions{})
			}
			if err != nil {
				return err
			}
		}
	}
	if err := os.MkdirAll(targetPath, os.ModePerm); err != nil {
		return err
	}
	source := task.ComposeDetail.Setting.Store
	envList := slices.Clip(task.ComposeDetail.Setting.Environment)
	if task.ComposeDetail.Setting.IsPlugin() {
		if task.ComposeDetail.Name != source.AppName {
			return function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
		}
		var hostDir string
		dataDir := path.Join("/dpanel/plugin", source.AppName)
		dpanelInfo := Setting{}.GetDPanelInfo()
		// 独立子挂载优先，命名卷不能当作宿主机路径使用。
		var dataMount types.VolumeItem
		for _, mount := range dpanelInfo.DataMounts {
			if len(mount.Dest) > len(dataMount.Dest) && (dataDir == mount.Dest || strings.HasPrefix(dataDir, mount.Dest+"/")) {
				dataMount = mount
			}
		}
		if dataMount.Type == "bind" && dataMount.Host != "" {
			hostDir = path.Join(function.PathSeparatorToSlash(dataMount.Host), strings.TrimPrefix(dataDir, dataMount.Dest))
		}
		envList = append(envList,
			types.NewEnvItemFromKV(define.PluginEnvDataHost, hostDir),
			types.NewEnvItemFromKV(define.PluginEnvDataVolume, "dpanel-plugin-"+source.AppName),
		)
	}
	if slices.ContainsFunc(source.Runtime.Cap, func(item accessor.StoreAppCap) bool { return item.Name == define.StoreAppCapCredential }) {
		name := "plugin." + task.ComposeDetail.Name
		app, err := (OAuthApp{}).createOAuthApp(name, nil)
		if err != nil {
			return err
		}
		// 安装和更新共用入口，默认权限不能覆盖该环境已有的授权。
		envName := dockerSdk.DockerEnv.Name
		if app.GetPermission(envName) == nil {
			if err = app.SetPermission(envName, &accessor.OAuthAppPermission{Api: []string{"*"}}); err != nil {
				return err
			}
		}
		envList = append(envList,
			types.NewEnvItemFromKV(define.StoreEnvAppID, app.Id),
			types.NewEnvItemFromKV(define.StoreEnvAppSecret, app.Secret),
		)
	}
	envLineList := make([]string, 0, len(envList))
	for _, item := range envList {
		envLineList = append(envLineList, fmt.Sprintf("%s=%s", item.Name, strconv.Quote(strings.ReplaceAll(item.Value, "$", "$$"))))
	}
	return os.WriteFile(filepath.Join(targetPath, define.ComposeDefaultEnvFileName), []byte(strings.Join(envLineList, "\n")), 0o600)
}
