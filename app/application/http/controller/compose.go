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
	"github.com/donknap/dpanel/app/common/logic/store"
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

	composeFile, _, err := composeRow.Setting.GetUriPath(composeRow.Name)
	if err != nil {
		return
	}
	sourceDir := filepath.Dir(composeFile)
	if registered := composeRow.Setting.Store; composeRow.Setting.Type == accessor.ComposeTypeStore && registered != nil {
		if sourceDir != (storage.Local{}).GetComposeProjectPath(composeRow.Setting.DockerEnvName, function.SafeFileName(composeRow.Name)) {
			err = function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
			return
		}
		var storeRow *entity.Store
		storeRow, err = dao.Store.Where(dao.Store.Name.Eq(registered.Name)).First()
		if err != nil {
			return
		}
		if storeRow.Setting == nil || storeRow.Setting.Type != registered.Type || storeRow.Setting.Url != registered.Url {
			err = function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)
			return
		}
		var version accessor.StoreAppVersionItem
		_, version, err = store.GetApp(storeRow, accessor.StoreAppInstallDetail{StoreId: storeRow.ID, AppName: registered.AppName, Version: registered.AppVersion})
		if err != nil {
			return
		}
		composePath := function.SlashPathToSystem(version.ComposeFile)
		var storeRoot, appStore, templateDir *os.Root
		storeRoot, err = os.OpenRoot(storage.Local{}.GetStorePath())
		if err != nil {
			return
		}
		defer storeRoot.Close()
		appStore, err = storeRoot.OpenRoot(storeRow.Name)
		if err != nil {
			return
		}
		defer appStore.Close()
		relPath, _ := filepath.Rel(storeRow.Name, composePath) // GetApp 已校验模板路径位于该商店内。
		templateDir, err = appStore.OpenRoot(filepath.Dir(relPath))
		if err != nil {
			return
		}
		defer templateDir.Close()
		var fileList []string
		fileList, err = function.CopyDir(sourceDir, templateDir.Name(), function.CopyDirOption{
			Mode:            function.CopyModeSkip,
			ExcludeFileList: []string{filepath.Base(composePath), define.ComposeProjectDeployOverrideFileName, define.ComposeDefaultEnvFileName},
		})
		defer func() {
			if err != nil {
				for index := len(fileList) - 1; index >= 0; index-- {
					if removeErr := os.Remove(fileList[index]); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
						err = errors.Join(err, removeErr)
					}
				}
			}
		}()
		if err != nil {
			return
		}
	}
	script := composeRow.Setting.Script
	if script != nil && script.Init != "" && !script.InitDone && (composeRow.Setting.Type != accessor.ComposeTypeOutPath || composeRow.Setting.IsDelegate()) {
		if err = script.Run(http.Request.Context(), sourceDir, compose.ScriptInit); err == nil {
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
	tasker, _, err := (logic.Compose{}).GetTasker(dockerSdk, composeRow)
	if err != nil {
		return
	}
	if err = (logic.Compose{}).ValidateRelativeBindMounts(tasker); err != nil {
		return
	}
	sourceDir = filepath.Dir(tasker.ComposeFiles[0])
	targetDir := tasker.WorkingDir
	if composeRow.Setting.Type == accessor.ComposeTypeOutPath && !composeRow.Setting.IsDelegate() {
		return
	}
	if function.IsRunInDocker() {
		workingDir := function.SlashPathToSystem(targetDir)
		if hostDir, ok := function.WindowsPathToSlash(targetDir); ok {
			workingDir = filepath.Join("/mnt/host", strings.TrimPrefix(hostDir, "/"))
		}
		err = (logic.Compose{}).SyncLocalDir(sourceDir, workingDir)
	}
	if err == nil && dockerSdk.DockerEnv.IsRemote() {
		hostTarget := composeRow.Setting.Type == accessor.ComposeTypeOutPath
		if composeRow.Setting.Type == accessor.ComposeTypeStore {
			// 命名卷和盘符路径走现有数据挂载；宿主机绝对路径直接使用部署的工作目录。
			hostTarget = path.IsAbs(targetDir) && !strings.HasPrefix(targetDir, define.ComposeVolumeCheckPath+"/")
		}
		err = (logic.Compose{}).SyncRemoteDir(http, dockerSdk, sourceDir, targetDir, hostTarget)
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
	backup, err := logic.NewComposeBackup(composeRow)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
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
	composeFile, overrideFile, err := composeRow.Setting.GetUriPath(composeRow.Name)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	composeDir := filepath.Dir(composeFile)
	if err = backup.Backup(); err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	defer func() {
		if err != nil {
			if params.Id == "" && composeRow.ID == 0 {
				err = errors.Join(err, backup.Restore())
			}
			self.JsonResponseWithError(http, fmt.Errorf("save compose with backup %q: %w", backup.Id, err), 500)
		}
	}()
	composeRow.Setting.Environment = params.Environment
	if err = os.MkdirAll(composeDir, os.ModePerm); err != nil {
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
	envFilePath := filepath.Join(composeDir, define.ComposeDefaultEnvFileName)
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
	fileInfo, err := os.Stat(composeFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
	composeRow.Setting.Dangling = errors.Is(err, os.ErrNotExist) || fileInfo.Size() == 0
	err = nil
	if composeRow.Setting.Type == accessor.ComposeTypeOutPath && !composeRow.Setting.IsDelegate() {
		self.JsonResponseWithoutError(http, gin.H{
			"id":       composeRow.Name,
			"backupId": backup.Id,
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
		"backupId": backup.Id,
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
		if _, i, ok := function.PluckArrayItemWalk(composeList, func(dbItem *entity.Compose) bool {
			return dbItem.Name == runItem.Name
		}); ok {
			composeList[i].Setting.Status = runItem.Status
			composeList[i].Setting.UpdatedAt = runItem.UpdatedAt.Local().Format(time.DateTime)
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
		if params.Type == "plugin" {
			return item.Setting.Store == nil || item.Setting.Store.Name != define.StoreSystemPluginName
		}
		return item.Setting.Store != nil && item.Setting.Store.Name == define.StoreSystemPluginName
	})
	for _, item := range composeList {
		_, _, err := (logic.Compose{}).GetTasker(dockerSdk, item)
		item.Setting.Dangling = errors.Is(err, logic.ErrMissingComposeFile)
	}

	sort.Slice(composeList, func(i, j int) bool {
		return composeList[i].Name < composeList[j].Name
	})

	self.JsonResponseWithoutError(http, gin.H{
		"list":          composeList,
		"containerList": logic.Compose{}.Ps(),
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

	tasker, _, err := (logic.Compose{}).GetTasker(dockerSdk, composeRow)
	if errors.Is(err, function.ErrorMessage(define.ErrorMessageComposeNameInvalid)) {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	composeRow.Setting.Dangling = errors.Is(err, logic.ErrMissingComposeFile)
	data := gin.H{
		"yaml":          [2]string{},
		"task":          subTask,
		"project":       &types.Project{},
		"containerList": logic.Compose{}.Ps(composeRow.Name),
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
	} else if !errors.Is(err, logic.ErrMissingComposeFile) {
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
	}
	var err error
	targetPath := storage.Local{}.GetComposeProjectPath(dockerEnvName, params.Name)

	if sourcesync.IsGit(params.Uri) {
		err = sourcesync.ByGit(http.Request.Context(), params.Uri, targetPath, storage.Local{}.GetLocalTempDir(), sourcesync.GitOption{})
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

	optionList, err := (logic.Compose{}).ComposeProjectOptionsFn(yamlRow)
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
