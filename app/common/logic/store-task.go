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
	"github.com/compose-spec/compose-go/v2/template"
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
	"gopkg.in/yaml.v3"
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
	envList := task.ComposeDetail.Setting.Environment
	if source := task.ComposeDetail.Setting.Store; source.Name == define.StoreSystemPluginName {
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
		pluginEnvList := []types.EnvItem{
			types.NewEnvItemFromKV("DP_PLUGIN_DATA_HOST", hostDir),
			types.NewEnvItemFromKV("DP_PLUGIN_DATA_VOLUME", "dpanel-plugin-"+source.AppName),
		}
		const appIdKey = "DP_PLUGIN_APP_ID"
		const appSecretKey = "DP_PLUGIN_APP_SECRET"
		for _, content := range task.Yaml {
			if source.Type != define.StoreTypeDPanel || !strings.Contains(content, appIdKey) {
				continue
			}
			var config map[string]any
			if err := yaml.Unmarshal([]byte(content), &config); err != nil {
				return fmt.Errorf("parse plugin compose yaml: %w", err)
			}
			if _, ok := template.ExtractVariables(config, nil)[appIdKey]; !ok {
				continue
			}
			app, err := (Plugin{}).createOAuthApp(dockerSdk.DockerEnv.GetComposeEnvName() + "." + source.AppName)
			if err != nil {
				return err
			}
			// 详情会合并 .env，重新安装时不能让表单回传的旧凭证覆盖新值。
			envList = slices.DeleteFunc(envList, func(item types.EnvItem) bool {
				return item.Name == appIdKey || item.Name == appSecretKey
			})
			task.ComposeDetail.Setting.Environment = envList
			pluginEnvList = append(pluginEnvList,
				types.NewEnvItemFromKV(appIdKey, app.Id),
				types.NewEnvItemFromKV(appSecretKey, app.Secret),
			)
			break
		}
		envList = append(slices.Clip(envList), pluginEnvList...)
	}
	envLineList := make([]string, 0, len(envList))
	for _, item := range envList {
		envLineList = append(envLineList, fmt.Sprintf("%s=%s", item.Name, strconv.Quote(strings.ReplaceAll(item.Value, "$", "$$"))))
	}
	return os.WriteFile(filepath.Join(targetPath, define.ComposeDefaultEnvFileName), []byte(strings.Join(envLineList, "\n")), 0o600)
}
