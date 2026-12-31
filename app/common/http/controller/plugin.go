package controller

import (
	"context"
	"errors"
	"log/slog"
	nethttp "net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/donknap/dpanel/app/common/logic"
	"github.com/donknap/dpanel/app/common/logic/store"
	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/dao"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/archive"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/gin-gonic/gin"
	"github.com/we7coreteam/w7-rangine-go/v2/src/http/controller"
	"gorm.io/datatypes"
	"gorm.io/gen"
	"gorm.io/gorm"
)

type Plugin struct {
	controller.Abstract
}

const pluginProxyCookie = "DPanelPluginProxy"

func (self Plugin) GetCredentialList(http *gin.Context) {
	user := http.MustGet("userInfo").(logic.UserInfo)
	app := logic.OAuthApp{UserId: user.UserId}
	rowList, err := app.CredentialQuery().Order(dao.Setting.ID.Desc()).Find()
	if err != nil {
		self.JsonResponseWithServerError(http, err)
		return
	}
	list := make([]gin.H, 0, len(rowList))
	for _, row := range rowList {
		if row.Value == nil || row.Value.OAuthApp == nil {
			continue
		}
		credential := row.Value.OAuthApp
		list = append(list, gin.H{
			"id":          credential.Id,
			"name":        credential.Name,
			"description": credential.Description,
			"expireAt":    credential.ExpireAt,
			"enable":      credential.Enable,
		})
	}
	self.JsonResponseWithoutError(http, gin.H{"list": list})
}

func (self Plugin) CreateCredential(http *gin.Context) {
	http.Header("Cache-Control", "no-store")
	var params struct {
		logic.OAuthAppCreateOption
		Enable *bool `json:"enable"`
	}
	if !self.Validate(http, &params) {
		return
	}
	user := http.MustGet("userInfo").(logic.UserInfo)
	client := logic.OAuthApp{UserId: user.UserId}
	if params.Id == "" {
		sdk, err := docker.NewClientWithUser(http)
		if err != nil {
			self.JsonResponseWithServerError(http, err)
			return
		}
		client.Permission = map[string]*accessor.OAuthAppPermission{
			sdk.DockerEnv.Name: {Api: []string{
				"/app/*",
				"/common/home/usage",
				"/common/home/get-stat-list",
				"/common/env/get-list",
				"/common/registry/get-list",
				"/common/tag/get-list",
				"/common/plugin/get-list",
				"/common/panel/usage",
			}},
		}
	} else if params.Enable != nil {
		lock := storage.NewMutex(logic.OAuthCredentialLock)
		lock.Lock()
		defer lock.Unlock()
		row, err := client.GetCredential(params.Id)
		if err != nil {
			self.JsonResponseWithServerError(http, err)
			return
		}
		app := row.Value.OAuthApp
		if *params.Enable && app.IsExpire() {
			self.JsonResponseWithError(http, errors.New("invalid OAuth credential expiration time"), 400)
			return
		}
		if app.Enable != *params.Enable {
			app.Enable = *params.Enable
			if err = client.UpdateCredential(row); err != nil {
				self.JsonResponseWithServerError(http, err)
				return
			}
		}
		self.JsonSuccessResponse(http)
		return
	}
	app, err := client.IssueSecret(params.OAuthAppCreateOption)
	if err != nil {
		self.JsonResponseWithServerError(http, err)
		return
	}
	self.JsonResponseWithoutError(http, gin.H{"id": app.Id, "secret": app.Secret})
}

func (self Plugin) DeleteCredential(http *gin.Context) {
	var params struct {
		Id string `json:"id" binding:"required"`
	}
	if !self.Validate(http, &params) {
		return
	}
	user := http.MustGet("userInfo").(logic.UserInfo)
	app := logic.OAuthApp{UserId: user.UserId}
	lock := storage.NewMutex(logic.OAuthCredentialLock)
	lock.Lock()
	defer lock.Unlock()
	result, err := app.CredentialQuery().Where(gen.Cond(datatypes.JSONQuery("value").Equals(params.Id, "oauthApp", "id"))...).Delete()
	if err != nil {
		self.JsonResponseWithServerError(http, err)
		return
	}
	if result.RowsAffected == 0 {
		self.JsonResponseWithServerError(http, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted))
		return
	}
	self.JsonSuccessResponse(http)
}

func (self Plugin) Upload(http *gin.Context) {
	var params struct {
		Path string `json:"path" binding:"required"`
	}
	if !self.Validate(http, &params) {
		return
	}
	local := storage.Local{}
	file, archivePath, err := local.GetTempFile(filepath.Base(params.Path))
	if err != nil {
		self.JsonResponseWithServerError(http, err)
		return
	}
	defer file.Close()

	content, _ := archive.ReadFile(file, "manifest.yaml", archive.ReadOption{MaxBytes: 1 << 20})
	manifest, err := store.NewPluginManifest(content)
	if err != nil {
		if errors.Is(err, store.ErrPluginNameInvalid) {
			err = function.ErrorMessage(define.ErrorMessagePluginNameInvalid)
		} else {
			err = function.ErrorMessage(define.ErrorMessageCommonFileParseFailed, "name", "manifest.yaml", "error", err.Error())
		}
		self.JsonResponseWithServerError(http, err)
		return
	}
	name := manifest.Plugin.Name
	if strings.HasPrefix(name, "dp-") || strings.HasPrefix(name, "dp_") {
		self.JsonResponseWithServerError(http, function.ErrorMessage(define.ErrorMessagePluginNameInvalid))
		return
	}
	if err = (logic.Plugin{}).CheckPanelVersion(manifest.Plugin.PanelMinVersion); err != nil {
		self.JsonResponseWithServerError(http, err)
		return
	}
	if _, err = archive.ReadList(file, archive.ReadOption{MaxBytes: 256 << 20}); err != nil {
		self.JsonResponseWithServerError(http, function.ErrorMessage(define.ErrorMessageCommonFileParseFailed, "name", name, "error", err.Error()))
		return
	}

	// 避免商店建索引时读取尚未解压完成的插件。
	lock := storage.NewMutex(define.StoreSystemPluginName)
	lock.Lock()
	defer lock.Unlock()
	shopPath := filepath.Join(local.GetStorePath(), define.StoreSystemPluginName)
	localPath := filepath.Join(shopPath, "local")
	for _, dir := range []string{shopPath, localPath} {
		if err = os.MkdirAll(dir, 0755); err != nil {
			self.JsonResponseWithServerError(http, err)
			return
		}
		info, err := os.Lstat(dir)
		if err != nil {
			self.JsonResponseWithServerError(http, err)
			return
		}
		if !info.IsDir() {
			self.JsonResponseWithServerError(http, os.ErrPermission)
			return
		}
	}
	if err = function.SafeDeleteAll(localPath, name); err != nil {
		self.JsonResponseWithServerError(http, err)
		return
	}
	if err = archive.UnArchive(archivePath, filepath.Join(localPath, name)); err != nil {
		err = errors.Join(err, function.SafeDeleteAll(localPath, name))
		self.JsonResponseWithServerError(http, function.ErrorMessage(define.ErrorMessageCommonFileParseFailed, "name", name, "error", err.Error()))
		return
	}
	self.JsonResponseWithoutError(http, gin.H{"name": name})
}

func (self Plugin) Delete(http *gin.Context) {
	var params struct {
		Name string `json:"name" binding:"required"`
	}
	if !self.Validate(http, &params) {
		return
	}
	if !store.LocalPluginNamePattern.MatchString(params.Name) {
		self.JsonResponseWithServerError(http, os.ErrPermission)
		return
	}
	slog.Info("delete local plugin", "name", params.Name)
	lock := storage.NewMutex(define.StoreSystemPluginName)
	lock.Lock()
	defer lock.Unlock()
	shopPath := filepath.Join(storage.Local{}.GetStorePath(), define.StoreSystemPluginName)
	localPath := filepath.Join(shopPath, "local")
	for _, dir := range []string{shopPath, localPath} {
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			self.JsonSuccessResponse(http)
			return
		}
		if err != nil {
			self.JsonResponseWithServerError(http, err)
			return
		}
		if !info.IsDir() {
			self.JsonResponseWithServerError(http, os.ErrPermission)
			return
		}
	}
	if err := function.SafeDeleteAll(localPath, params.Name); err != nil {
		self.JsonResponseWithServerError(http, err)
		return
	}
	self.JsonSuccessResponse(http)
}

func (self Plugin) Prepare(http *gin.Context) {
	http.Header("Cache-Control", "no-store")
	var params struct {
		PluginName string `json:"pluginName" binding:"required"`
		EntryName  string `json:"entryName" binding:"required"`
	}
	if !self.Validate(http, &params) {
		return
	}
	user := http.MustGet("userInfo").(logic.UserInfo)
	// OAuth 应用只能使用已授权的 API，不能换取面板用户的页面代理权限。
	if user.AppId != "" {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageUserNoPermission), nethttp.StatusForbidden)
		return
	}
	sdk, err := docker.NewClientWithUser(http)
	if err != nil {
		self.JsonResponseWithServerError(http, err)
		return
	}
	ctx, cancel := context.WithCancel(http.Request.Context())
	defer cancel()
	stop := context.AfterFunc(sdk.Ctx, cancel)
	defer stop()
	token, err := (logic.Plugin{}).PrepareProxy(ctx, sdk, user, params.PluginName, params.EntryName)
	if err != nil {
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound), errors.Is(err, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)):
			self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted), nethttp.StatusNotFound)
		case errors.Is(err, function.ErrorMessage(define.ErrorMessageUserNoPermission)):
			self.JsonResponseWithError(http, err, nethttp.StatusForbidden)
		default:
			self.JsonResponseWithServerError(http, err)
		}
		return
	}
	entryPath := path.Join(function.RouterRootPlugin(), params.PluginName, params.EntryName) + "/"
	cookie := &nethttp.Cookie{
		Name:     pluginProxyCookie,
		Value:    token,
		Path:     (&url.URL{Path: entryPath}).EscapedPath(),
		HttpOnly: true,
		Secure:   http.Request.TLS != nil || strings.EqualFold(http.GetHeader("X-Forwarded-Proto"), "https"),
		SameSite: nethttp.SameSiteStrictMode,
	}
	if err := cookie.Valid(); err != nil {
		self.JsonResponseWithServerError(http, err)
		return
	}
	nethttp.SetCookie(http.Writer, cookie)
	self.JsonSuccessResponse(http)
}

func (self Plugin) Proxy(http *gin.Context) {
	r := http.Request
	if origin := r.Header.Get("Origin"); origin != "" && origin != "https://"+r.Host && origin != "http://"+r.Host {
		http.AbortWithStatus(nethttp.StatusForbidden)
		return
	}
	if r.Method == nethttp.MethodConnect || r.Method == nethttp.MethodTrace || r.URL.Query().Has("token") {
		http.AbortWithStatus(nethttp.StatusForbidden)
		return
	}
	cookie, err := r.Cookie(pluginProxyCookie)
	if err != nil || cookie.Value == "" {
		http.AbortWithStatus(nethttp.StatusUnauthorized)
		return
	}
	sdk, err := docker.NewClientWithUser(http)
	if err != nil {
		self.JsonResponseWithServerError(http, err)
		return
	}
	proxy := (logic.Plugin{}).Proxy(sdk, cookie.Value, http.Param("pluginName"), http.Param("entryName"))
	if proxy == nil {
		http.AbortWithStatus(nethttp.StatusUnauthorized)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(sdk.Ctx, cancel)
	defer stop()
	proxy.ServeHTTP(http.Writer, r.WithContext(ctx))
}

func (self Plugin) GetList(http *gin.Context) {
	var params struct {
		StoreId int32  `json:"storeId" binding:"gte=0"`
		Keyword string `json:"keyword"`
	}
	if !self.Validate(http, &params) {
		return
	}
	query := dao.Store.Where(dao.Store.Name.Eq(define.StoreSystemPluginName)).Where(gen.Cond(
		datatypes.JSONQuery("setting").Equals(define.StoreTypeDPanel, "type"),
	)...)
	if params.StoreId > 0 {
		query = query.Where(dao.Store.ID.Eq(params.StoreId))
	}
	storeRow, err := query.First()
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	appList := make([]accessor.StoreAppDetail, 0)
	keyword := strings.ToLower(strings.TrimSpace(params.Keyword))
	for _, app := range storeRow.Setting.Apps {
		appName := strings.ToLower(app.Name)
		if keyword != "" && !strings.Contains(appName, keyword) && !strings.Contains(strings.ToLower(app.Title), keyword) {
			match := false
			for _, title := range app.Titles {
				if strings.Contains(strings.ToLower(title), keyword) {
					match = true
					break
				}
			}
			if !match {
				continue
			}
		}
		appList = append(appList, app)
	}
	sort.Slice(appList, func(i, j int) bool {
		return appList[i].Name < appList[j].Name
	})
	storeRow.Setting.Apps = appList
	self.JsonResponseWithoutError(http, gin.H{"info": storeRow})
}
