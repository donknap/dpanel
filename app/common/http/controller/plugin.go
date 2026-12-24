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
	"github.com/donknap/dpanel/app/common/logic/oauth"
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
	if !function.IsSafeString(params.PluginName, function.StringRuleName) || !function.IsSafeString(params.EntryName, function.StringRuleName) ||
		strings.ContainsAny(params.PluginName, "?#%;") || strings.ContainsAny(params.EntryName, "?#%;") {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted), nethttp.StatusNotFound)
		return
	}
	entryPath := path.Join(function.RouterRootPlugin(), params.PluginName, params.EntryName) + "/"
	cookie := &nethttp.Cookie{
		Name:     oauth.AuthTokenName,
		Value:    strings.TrimPrefix(http.GetHeader(oauth.AuthTokenName), "Bearer "),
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
	sdk, err := docker.NewClientWithUser(http)
	if err != nil {
		self.JsonResponseWithServerError(http, err)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(sdk.Ctx, cancel)
	defer stop()
	proxy, err := (logic.Plugin{}).Proxy(ctx, sdk, http.Param("pluginName"), http.Param("entryName"))
	if err != nil {
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound), errors.Is(err, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)):
			http.AbortWithStatus(nethttp.StatusNotFound)
		case errors.Is(err, function.ErrorMessage(define.ErrorMessageUserNoPermission)):
			http.AbortWithStatus(nethttp.StatusForbidden)
		default:
			self.JsonResponseWithServerError(http, err)
		}
		return
	}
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
