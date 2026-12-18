package controller

import (
	"context"
	"errors"
	nethttp "net/http"
	"net/url"
	"path"
	"sort"
	"strings"

	"github.com/donknap/dpanel/app/common/logic"
	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/dao"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/docker"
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
		Name:     define.AuthTokenName,
		Value:    strings.TrimPrefix(http.GetHeader(define.AuthTokenName), "Bearer "),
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
