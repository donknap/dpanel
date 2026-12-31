package controller

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	http2 "net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/donknap/dpanel/app/application/logic"
	commonLogic "github.com/donknap/dpanel/app/common/logic"
	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/dao"
	"github.com/donknap/dpanel/common/entity"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/compose"
	"github.com/donknap/dpanel/common/service/docker"
	types2 "github.com/donknap/dpanel/common/service/docker/types"
	"github.com/donknap/dpanel/common/service/storage"
	sourcesync "github.com/donknap/dpanel/common/service/sync"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/donknap/dpanel/common/types/event"
	"github.com/gin-gonic/gin"
	"github.com/we7coreteam/w7-rangine-go/v2/pkg/support/facade"
	"github.com/we7coreteam/w7-rangine-go/v2/src/http/controller"
	"gorm.io/datatypes"
	"gorm.io/gen"
	"gorm.io/gen/field"
	"gorm.io/gorm"
)

type Compose struct {
	controller.Abstract
}

func (self Compose) SyncDir(http *gin.Context) {
	type ParamsValidate struct {
		Id       string `json:"id" binding:"required"`
		Force    bool   `json:"force"`    // 仅控制是否删除远程执行目录中的多余条目。
		BackupId string `json:"backupId"` // 同步失败时只回退到本次保存对应的备份；不传则不回退，不按任务查找最近一次备份。
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	id, err := strconv.ParseInt(params.Id, 10, 32)
	if err != nil || id <= 0 {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted), 500)
		return
	}
	dockerSdk, err := docker.NewClientWithUser(http)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	// 同一任务的同步必须先取得锁再读记录，避免两个请求都按未初始化执行。
	lock := storage.NewMutex(fmt.Sprintf("compose:sync-dir:%d", id))
	lock.Lock()
	defer lock.Unlock()
	composeRow, err := (logic.Compose{}).Get(params.Id)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	if composeRow.Setting.DockerEnvName != dockerSdk.DockerEnv.GetComposeEnvName() {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted), 500)
		return
	}
	backup, err := logic.GetComposeBackup(params.BackupId, composeRow)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	defer func() {
		if err != nil {
			if backup != nil {
				if restoreErr := backup.Restore(); restoreErr != nil {
					err = errors.Join(err, restoreErr)
				}
			}
			self.JsonResponseWithError(http, err, 500)
			return
		}
		if backup != nil {
			storage.Cache.Set(fmt.Sprintf(storage.CacheKeyComposeBackup, backup.Id), backup, time.Hour)
		}
		self.JsonSuccessResponse(http)
	}()

	composeDir := logic.ComposeDir{}
	storageDir, _, err := composeDir.GetTaskPath(composeRow)
	if err != nil {
		return
	}
	remoteOption := sourcesync.DirOption{DeleteExtra: params.Force}
	if store := composeRow.Setting.Store; composeRow.Setting.Type == accessor.ComposeTypeStore && store != nil {
		var template *accessor.ComposeStoreOption
		storeOption := sourcesync.DirOption{}
		if composeRow.Setting.IsPlugin() {
			// 插件使用本地源的当前文件，不改写记录的安装版本。
			current := *store
			current.AppVersion = ""
			template = &current
			storeOption.DeleteExtra = true
		} else if store.AppVersion != "" && !store.SyncDone {
			template = store
			storeOption.SkipExistingFile = true
		}

		var protectEntryList []string
		if storeOption.DeleteExtra || remoteOption.DeleteExtra && dockerSdk.DockerEnv.IsRemote() {
			var tasker *compose.Task
			tasker, err = (logic.Compose{}).GetTasker(dockerSdk, composeRow)
			if err != nil {
				return
			}
			if err = tasker.ValidateRelativeBindMounts(); err != nil {
				return
			}
			protectEntryList, err = tasker.GetProtectEntryList()
			if err != nil {
				return
			}
			if remoteOption.DeleteExtra {
				remoteOption.SkipRemoveEntryList = protectEntryList
			}
		}
		if template != nil {
			// 模板只能同步到任务自己的目录，不能写入上级共享目录。
			rootDir, _ := composeDir.GetRootPath(composeRow.Setting.DockerEnvName)
			if storageDir != filepath.Join(rootDir, function.SafeFileName(composeRow.Name)) {
				err = os.ErrPermission
				return
			}
			for _, uri := range composeRow.Setting.Uri {
				storeOption.SkipCopyEntryList = append(storeOption.SkipCopyEntryList, path.Base(function.PathSeparatorToSlash(uri)))
			}
			if storeOption.DeleteExtra {
				storeOption.SkipRemoveEntryList = slices.Concat(protectEntryList, storeOption.SkipCopyEntryList)
			}
			if err = composeDir.SyncStoreDir(*template, storageDir, storeOption); err != nil {
				return
			}
		}
	}
	script := composeRow.Setting.Script
	if script != nil && script.Init != "" && !script.InitDone && (composeRow.Setting.Type != accessor.ComposeTypeOutPath || composeRow.Setting.IsDelegate()) {
		if err = script.Run(http.Request.Context(), storageDir, compose.ScriptInit); err == nil {
			script.InitDone = true
			if err = dao.Compose.Save(composeRow); err != nil {
				return
			}
		} else {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				return
			}
			// 兼容既有商店：非零退出允许继续同步，但下次仍可重试。
			slog.Debug("compose init script failed", "task", composeRow.Name, "error", err)
		}
	}
	tasker, err := (logic.Compose{}).GetTasker(dockerSdk, composeRow)
	if err != nil {
		return
	}
	if err = tasker.Validate(); err != nil {
		err = function.ErrorMessage(define.ErrorMessageComposeParseYamlIncorrect, "error", err.Error())
		return
	}
	if err = tasker.ValidateRelativeBindMounts(); err != nil {
		return
	}
	if composeRow.Setting.Type == accessor.ComposeTypeOutPath && !composeRow.Setting.IsDelegate() {
		return
	}
	storageDir = tasker.Project.WorkingDir
	workingDir := tasker.WorkingDir
	if function.IsRunInDocker() {
		err = composeDir.SyncHostDir(storageDir, workingDir)
	}
	if err == nil && dockerSdk.DockerEnv.IsRemote() {
		if remoteOption.DeleteExtra {
			// init 可能更新配置；远端清理也必须保护更新后的依赖。
			var protectEntryList []string
			protectEntryList, err = tasker.GetProtectEntryList()
			if err != nil {
				return
			}
			remoteOption.SkipRemoveEntryList = append(remoteOption.SkipRemoveEntryList, protectEntryList...)
		}
		err = composeDir.SyncRemoteDir(dockerSdk, storageDir, workingDir, remoteOption)
	}
}

func (self Compose) Create(http *gin.Context) {
	type ParamsValidate struct {
		Id           string           `json:"id"`
		Title        string           `json:"title"`
		Name         string           `json:"name" binding:"required,lowercase"`
		Type         string           `json:"type" binding:"required"`
		Yaml         string           `json:"yaml"`
		YamlOverride string           `json:"yamlOverride"`
		RemoteUrl    string           `json:"remoteUrl"`
		Environment  []types2.EnvItem `json:"environment"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}

	dockerSdk, err := docker.NewClientWithUser(http)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	dockerEnvName := dockerSdk.DockerEnv.GetComposeEnvName()
	var composeRow *entity.Compose

	if params.Id != "" {
		composeRow, err = logic.Compose{}.Get(params.Id)
		if err != nil {
			self.JsonResponseWithError(http, err, 500)
			return
		}
		if params.Type != composeRow.Setting.Type && (composeRow.Setting.Type == accessor.ComposeTypeStore || params.Type == accessor.ComposeTypeStore) {
			self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted), 500)
			return
		}
		if composeRow.Setting.Type == accessor.ComposeTypeStore && params.Environment == nil {
			params.Environment = composeRow.Setting.Environment
		}
	} else {
		// 新建时应该先检测任务
		if v, _ := dao.Compose.Where(dao.Compose.Name.Eq(params.Name)).Where(gen.Cond(
			datatypes.JSONQuery("setting").Equals(dockerEnvName, "dockerEnvName"),
		)...).First(); v != nil {
			self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageCommonIdAlreadyExists, "name", params.Name), 500)
			return
		}
		containerList, err := dockerSdk.ContainerList(dockerSdk.Ctx, container.ListOptions{
			All: true,
			Filters: filters.NewArgs(
				filters.Arg(docker.ContainerFilterCompose, params.Name),
				filters.Arg(docker.ContainerFilterCompose, define.ComposeProjectPrefix+params.Name),
			),
		})
		if err != nil {
			self.JsonResponseWithError(http, err, 500)
			return
		}
		if len(containerList) > 0 {
			self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageCommonIdAlreadyExists, "name", params.Name), 500)
			return
		}
		createTime := time.Now().Local().Format(time.DateTime)
		composeRow = &entity.Compose{
			Title: params.Title,
			Name:  params.Name,
			Setting: &accessor.ComposeSettingOption{
				Type:          params.Type,
				Environment:   params.Environment,
				Uri:           make([]string, 0),
				RemoteUrl:     params.RemoteUrl,
				DockerEnvName: dockerEnvName,
				CreatedAt:     createTime,
				UpdatedAt:     createTime,
			},
		}
		if function.InArray([]string{
			accessor.ComposeTypeText, accessor.ComposeTypeRemoteUrl, accessor.ComposeTypeStoragePath, accessor.ComposeTypeStore,
		}, params.Type) {
			safeComposeName := function.SafeFileName(params.Name)
			composeRow.Setting.Uri = []string{
				path.Join(safeComposeName, define.ComposeProjectDeployComposeFileName),
			}
		}
	}

	if composeRow.Setting.DockerEnvName != dockerEnvName {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted), 500)
		return
	}
	var backup *logic.ComposeBackup
	if params.Id != "" || composeRow.Setting.Type != accessor.ComposeTypeStore {
		backup, err = logic.NewComposeBackup(composeRow)
		if err != nil {
			self.JsonResponseWithError(http, err, 500)
			return
		}
	}
	if params.Id != "" {
		if params.Title != "" {
			composeRow.Title = params.Title
		}
		if params.Type != "" {
			composeRow.Setting.Type = params.Type
		}
	}
	for index, uri := range composeRow.Setting.Uri {
		composeRow.Setting.Uri[index] = function.PathSeparatorToSlash(uri)
	}
	if composeRow.Setting.Type == accessor.ComposeTypeOutPath && len(composeRow.Setting.Uri) > 0 && composeRow.Setting.Delegate == nil {
		file, err := os.Open(function.SlashPathToSystem(composeRow.Setting.Uri[0]))
		if err == nil {
			_ = file.Close()
			composeRow.Setting.Delegate = function.Ptr(false)
		} else if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			composeRow.Setting.Delegate = function.Ptr(true)
		} else {
			self.JsonResponseWithError(http, err, 500)
			return
		}
	}
	storageDir, _, err := logic.ComposeDir{}.GetTaskPath(composeRow)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	composeFile := filepath.Join(storageDir, path.Base(composeRow.Setting.Uri[0]))
	overrideFile := filepath.Join(storageDir, composeRow.Setting.GetOverrideFileName(composeRow.Name))
	envFilePath := filepath.Join(storageDir, define.ComposeDefaultEnvFileName)
	var backupId string
	if backup != nil {
		if err = backup.Backup(envFilePath, composeFile, overrideFile); err != nil {
			self.JsonResponseWithError(http, err, 500)
			return
		}
		backupId = backup.Id
	}
	defer func() {
		if err == nil {
			return
		}
		if backup != nil {
			if params.Id == "" && composeRow.ID == 0 {
				err = errors.Join(err, backup.Restore())
			}
			err = fmt.Errorf("save compose with backup %q: %w", backup.Id, err)
		}
		self.JsonResponseWithError(http, err, 500)
	}()
	composeRow.Setting.Environment = params.Environment
	if err = os.MkdirAll(storageDir, os.ModePerm); err != nil {
		return
	}
	if params.Yaml != "" {
		if err = os.WriteFile(composeFile, []byte(params.Yaml), 0644); err != nil {
			return
		}
		if params.YamlOverride != "" {
			if err = os.WriteFile(overrideFile, []byte(params.YamlOverride), 0644); err != nil {
				return
			}
			if composeRow.Setting.Type != accessor.ComposeTypeOutPath {
				overrideUri := path.Join(path.Dir(composeRow.Setting.Uri[0]), define.ComposeProjectDeployOverrideFileName)
				if !function.InArray(composeRow.Setting.Uri, overrideUri) {
					composeRow.Setting.Uri = append(composeRow.Setting.Uri, overrideUri)
				}
			}
		} else {
			if err = os.Remove(overrideFile); err != nil && !errors.Is(err, os.ErrNotExist) {
				return
			}
			overrideUri := path.Join(path.Dir(composeRow.Setting.Uri[0]), filepath.Base(overrideFile))
			composeRow.Setting.Uri = slices.DeleteFunc(composeRow.Setting.Uri, func(uri string) bool {
				return uri == overrideUri || composeRow.Setting.IsDelegate() && uri == path.Join(path.Dir(composeRow.Setting.Uri[0]), fmt.Sprintf(define.ComposeProjectDeployOverrideOutPathFileName, composeRow.Name))
			})
		}
	}
	if err = (logic.Compose{}).WriteEnvFile(envFilePath, composeRow.Setting.Environment); err != nil {
		return
	}
	for index := range composeRow.Setting.Environment {
		if composeRow.Setting.Environment[index].Rule == nil {
			composeRow.Setting.Environment[index].Rule = &types2.EnvValueRule{Kind: types2.EnvValueRuleInEnvFile}
		} else {
			composeRow.Setting.Environment[index].Rule.Kind |= types2.EnvValueRuleInEnvFile
		}
	}
	_, err = os.Stat(composeFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
	composeRow.Setting.Dangling = errors.Is(err, os.ErrNotExist)
	err = nil
	if composeRow.Setting.Type == accessor.ComposeTypeOutPath && !composeRow.Setting.IsDelegate() {
		self.JsonResponseWithoutError(http, gin.H{
			"id":       composeRow.Name,
			"backupId": backupId,
		})
		return
	}
	createSuccess := false
	if composeRow.ID > 0 {
		composeRow.Setting.UpdatedAt = time.Now().Local().Format(time.DateTime)
		err = dao.Compose.Save(composeRow)
	} else {
		composeNew := *composeRow
		err = dao.Compose.Create(&composeNew)
		if err == nil {
			composeRow.ID = composeNew.ID
			createSuccess = true
		}
	}
	if err != nil {
		return
	}
	if createSuccess {
		facade.GetEvent().Publish(event.ComposeCreateEvent, event.ComposePayload{
			Compose: composeRow,
			Ctx:     http,
		})
	}

	self.JsonResponseWithoutError(http, gin.H{
		"id":       composeRow.ID,
		"backupId": backupId,
	})

	return
}

func (self Compose) GetList(http *gin.Context) {
	type ParamsValidate struct {
		Name string `json:"name"`
		Type string `json:"type" binding:"omitempty,oneof=compose plugin"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	dockerSdk, err := docker.NewClientWithUser(http)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	dockerEnvName := dockerSdk.DockerEnv.GetComposeEnvName()
	err = logic.Compose{}.Sync(dockerEnvName)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}

	query := dao.Compose.Order(dao.Compose.Name.Asc())
	keyword := ""
	if params.Name != "" {
		keyword = "%" + params.Name + "%"
		query = query.Where(field.Or(
			dao.Compose.Name.Like(keyword),
			dao.Compose.Title.Like(keyword),
		))
	}

	query = query.Where(gen.Cond(
		datatypes.JSONQuery("setting").Equals(dockerEnvName, "dockerEnvName"),
	)...)
	composeList, err := query.Find()
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}

	for i, item := range composeList {
		if !function.InArray([]string{
			accessor.ComposeStatusDeploying,
			accessor.ComposeStatusError,
		}, item.Setting.Status) {
			composeList[i].Setting.Status = accessor.ComposeStatusWaiting
		}
	}

	runComposeList := logic.Compose{}.Ls()
	for _, runItem := range runComposeList {
		if task, _, ok := function.PluckArrayItemWalk(composeList, func(dbItem *entity.Compose) bool {
			return dbItem.Name == runItem.Name
		}); ok {
			task.Setting.Status = runItem.Status
			task.Setting.UpdatedAt = runItem.UpdatedAt.Local().Format(time.DateTime)
			if err := (commonLogic.Plugin{}).CheckTunnel(dockerSdk.Name, task, runItem.ContainerList); err != nil {
				task.Setting.Status = accessor.ComposeStatusError
				slog.Warn("check compose tunnel", "env", dockerSdk.Name, "task", task.Name, "error", err)
			}
			continue
		}
		if keyword != "" && !strings.Contains(runItem.Name, params.Name) {
			continue
		}
		outPathTask := &entity.Compose{
			Name:  runItem.Name,
			Title: "",
			Setting: &accessor.ComposeSettingOption{
				Status:        runItem.Status,
				Uri:           runItem.ConfigFileList,
				Type:          accessor.ComposeTypeOutPath,
				DockerEnvName: dockerEnvName,
				Environment:   make([]types2.EnvItem, 0),
				UpdatedAt:     runItem.UpdatedAt.Local().Format(time.DateTime),
			},
		}
		composeList = append(composeList, outPathTask)
	}
	composeList = slices.DeleteFunc(composeList, func(item *entity.Compose) bool {
		return item.Setting.IsPlugin() != (params.Type == "plugin")
	})
	// 主 YAML 可能在面板外被删除或补回，不能沿用保存时的 dangling 状态。
	for _, item := range composeList {
		storageDir, _, err := (logic.ComposeDir{}).GetTaskPath(item)
		if err == nil {
			composeFile := filepath.Join(storageDir, path.Base(function.PathSeparatorToSlash(item.Setting.Uri[0])))
			_, err = os.Stat(composeFile)
		}
		item.Setting.Dangling = errors.Is(err, os.ErrNotExist)
		if err != nil && !item.Setting.Dangling {
			slog.Warn("check compose file failed", "task", item.Name, "error", err)
		}
	}

	sort.Slice(composeList, func(i, j int) bool {
		return composeList[i].Name < composeList[j].Name
	})

	self.JsonResponseWithoutError(http, gin.H{
		"list":          composeList,
		"containerList": logic.Compose{}.Ps(dockerSdk),
	})
	return
}

func (self Compose) GetDetail(http *gin.Context) {
	type ParamsValidate struct {
		Id            string `json:"id" binding:"required_without=Name"`
		Name          string `json:"name"`
		DockerEnvName string `json:"dockerEnvName" binding:"required_with=Name"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	dockerSdk, err := docker.NewClientWithUser(http)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	if params.Id == "" {
		composeRow, err := dao.Compose.Select(dao.Compose.ID).Where(dao.Compose.Name.Eq(params.Name)).Where(gen.Cond(
			datatypes.JSONQuery("setting").Equals(params.DockerEnvName, "dockerEnvName"),
		)...).First()
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				err = function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
			}
			self.JsonResponseWithError(http, err, 500)
			return
		}
		params.Id = strconv.FormatInt(int64(composeRow.ID), 10)
	}
	composeRow, err := logic.Compose{}.Get(params.Id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			err = function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
		}
		self.JsonResponseWithError(http, err, 500)
		return
	}

	if err = (logic.Compose{}).Sync(composeRow.Setting.DockerEnvName); err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	composeRow, err = (logic.Compose{}).Get(params.Id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			err = function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
		}
		self.JsonResponseWithError(http, err, 500)
		return
	}

	// 查询任务中是否包含子任务
	subTask := make([]*entity.Compose, 0)

	tasker, err := (logic.Compose{}).GetTasker(dockerSdk, composeRow)
	if errors.Is(err, function.ErrorMessage(define.ErrorMessageComposeNameInvalid)) {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	composeRow.Setting.Dangling = errors.Is(err, logic.ErrMissingComposeFile)
	if err == nil {
		err = tasker.Validate()
	}
	data := gin.H{
		"yaml":          [2]string{},
		"task":          subTask,
		"project":       &types.Project{},
		"containerList": logic.Compose{}.Ps(dockerSdk, composeRow.Name),
		"detail":        composeRow,
		"error":         "", // 详情页负责编辑和部署，所以这里即使有错也要正常的200 响应由前端来阻断或是增中其它操作
	}
	if tasker != nil {
		data["yaml"] = tasker.GetYaml()
	}
	if err == nil {
		composeRow.Setting.Environment = tasker.Environment
		data["project"] = tasker.Project
		data["workingDir"] = tasker.WorkingDir
	} else if !composeRow.Setting.Dangling {
		data["error"] = err.Error()
	}

	if run := (logic.Compose{}).LsItem(composeRow.Name); run != nil {
		composeRow.Setting.Status = run.Status
		composeRow.Setting.UpdatedAt = run.UpdatedAt.Format(time.DateTime)
	}

	self.JsonResponseWithoutError(http, data)
	return
}

func (self Compose) GetFromUri(http *gin.Context) {
	type ParamsValidate struct {
		Uri string `json:"uri" binding:"required,url"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	var err error
	content := make([]byte, 0)
	response, err := function.SafeHTTPGet(http.Request.Context(), params.Uri, 30*time.Second, 5<<20)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	defer func() {
		_ = response.Body.Close()
	}()
	if response.StatusCode != http2.StatusOK {
		self.JsonResponseWithError(http, fmt.Errorf("remote compose returned %s", response.Status), 500)
		return
	}
	content, err = io.ReadAll(response.Body)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	self.JsonResponseWithoutError(http, gin.H{
		"content": string(content),
	})
	return
}

func (self Compose) GetFromGit(http *gin.Context) {
	type ParamsValidate struct {
		Uri  string `json:"uri" binding:"required,url"`
		Name string `json:"name" binding:"required"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	dockerEnvName := docker.Sdk.DockerEnv.GetComposeEnvName()

	composeRow, _ := dao.Compose.Where(dao.Compose.Name.Eq(params.Name)).Where(gen.Cond(
		datatypes.JSONQuery("setting").Equals(dockerEnvName, "dockerEnvName"),
	)...).First()

	if composeRow == nil {
		createTime := time.Now().Local().Format(time.DateTime)
		composeRow = &entity.Compose{
			Name: params.Name,
			Setting: &accessor.ComposeSettingOption{
				Type:          accessor.ComposeTypeStoragePath,
				Environment:   make([]types2.EnvItem, 0),
				Uri:           []string{},
				RemoteUrl:     params.Uri,
				DockerEnvName: dockerEnvName,
				CreatedAt:     createTime,
				UpdatedAt:     createTime,
			},
		}
	} else if composeRow.Setting.RemoteUrl != params.Uri {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageCommonIdAlreadyExists, "name", params.Name), 500)
		return
	}
	var err error
	rootDir, _ := logic.ComposeDir{}.GetRootPath(dockerEnvName)
	targetPath := function.SafePathJoin(rootDir, params.Name)

	if sourcesync.IsGit(params.Uri) {
		workspace, err := (storage.Local{}).CreateTempDir("")
		if err != nil {
			self.JsonResponseWithError(http, err, 500)
			return
		}
		syncService, err := sourcesync.New(workspace)
		if err != nil {
			self.JsonResponseWithError(http, errors.Join(err, os.Remove(workspace)), 500)
			return
		}
		defer func() {
			if err := syncService.Close(); err != nil {
				slog.Warn("remove compose sync workspace", "error", err)
			}
		}()
		err = syncService.ByGit(http.Request.Context(), params.Uri, targetPath, sourcesync.GitOption{
			DirOption: sourcesync.DirOption{DeleteExtra: true},
		})
		if err != nil {
			self.JsonResponseWithError(http, err, 500)
			return
		}
	} else {
		err = sourcesync.ByUrl(http.Request.Context(), params.Uri, filepath.Join(targetPath, define.ComposeProjectDeployComposeFileName), sourcesync.UrlOption{
			Timeout:             30 * time.Second,
			MaxBytes:            5 << 20,
			RequireExistingFile: true,
		})
	}

	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}

	safeComposeName := function.SafeFileName(params.Name)
	for _, suffix := range accessor.ComposeFileNameSuffix {
		relYamlFilePath := filepath.Join(targetPath, suffix)
		if _, err = os.Stat(relYamlFilePath); err == nil {
			composeRow.Setting.Uri = append(composeRow.Setting.Uri, path.Join(safeComposeName, suffix))
			if _, err = os.Stat(filepath.Join(targetPath, define.ComposeProjectDeployOverrideFileName)); err == nil {
				composeRow.Setting.Uri = append(composeRow.Setting.Uri, path.Join(safeComposeName, define.ComposeProjectDeployOverrideFileName))
			}
			break
		}
	}
	composeRow.Setting.Uri = function.UniqueArrayWalk(composeRow.Setting.Uri, func(item string) string {
		return item
	})
	err = dao.Compose.Save(composeRow)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	self.JsonResponseWithoutError(http, gin.H{
		"id": composeRow.ID,
	})
	return
}

func (self Compose) Download(http *gin.Context) {
	type ParamsValidate struct {
		Id string `json:"id" binding:"required"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	if _, err := docker.NewClientWithUser(http); err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	yamlRow, err := logic.Compose{}.Get(params.Id)
	if err != nil {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted), 500)
		return
	}

	optionList, _, err := (logic.Compose{}).ComposeProjectOptionsFn(yamlRow)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	projectOptions, err := cli.NewProjectOptions(nil, optionList...)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	tasker := compose.Task{ComposeFiles: projectOptions.ConfigPaths}
	yaml := tasker.GetYaml()
	if yaml[0] == "" {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageComposeNotFoundYaml), 500)
		return
	}

	buffer := new(bytes.Buffer)
	zipWriter := zip.NewWriter(buffer)

	if yaml[0] != "" {
		zipHeader := &zip.FileHeader{
			Name:               filepath.Join(yamlRow.Name, "compose.yaml"),
			Method:             zip.Deflate,
			UncompressedSize64: uint64(len(yaml[0])),
			Modified:           time.Now(),
		}
		writer, _ := zipWriter.CreateHeader(zipHeader)
		_, err := writer.Write([]byte(yaml[0]))
		if err != nil {
			self.JsonResponseWithError(http, err, 500)
			return
		}
	}

	if yaml[1] != "" {
		zipHeader := &zip.FileHeader{
			Name:               filepath.Join(yamlRow.Name, define.ComposeProjectDeployOverrideFileName),
			Method:             zip.Deflate,
			UncompressedSize64: uint64(len(yaml[1])),
			Modified:           time.Now(),
		}
		writer, _ := zipWriter.CreateHeader(zipHeader)
		_, err := writer.Write([]byte(yaml[1]))
		if err != nil {
			self.JsonResponseWithError(http, err, 500)
			return
		}
	}

	if !function.IsEmptyArray(yamlRow.Setting.Environment) {
		content := strings.Join(function.PluckArrayWalk(yamlRow.Setting.Environment, func(item types2.EnvItem) (string, bool) {
			return item.String(), true
		}), "\n")
		zipHeader := &zip.FileHeader{
			Name:               filepath.Join(yamlRow.Name, define.ComposeDefaultEnvFileName),
			Method:             zip.Deflate,
			UncompressedSize64: uint64(len(content)),
			Modified:           time.Now(),
		}
		writer, _ := zipWriter.CreateHeader(zipHeader)
		_, err := writer.Write([]byte(content))
		if err != nil {
			self.JsonResponseWithError(http, err, 500)
			return
		}
	}
	_ = zipWriter.Close()

	http.Header("Content-Type", "application/zip")
	http.Header("Content-Disposition", "attachment; filename=export.zip")
	_, _ = http.Writer.Write(buffer.Bytes())
	return
}
