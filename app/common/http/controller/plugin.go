package controller

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/donknap/dpanel/app/common/logic"
	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/dao"
	"github.com/donknap/dpanel/common/function"
	common "github.com/donknap/dpanel/common/middleware"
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

func (self Plugin) Proxy(ctx *gin.Context) {
	r := ctx.Request
	if origin := r.Header.Get("Origin"); origin != "" && origin != "https://"+r.Host && origin != "http://"+r.Host {
		ctx.AbortWithStatus(http.StatusForbidden)
		return
	}
	if r.Method == http.MethodConnect || r.Method == http.MethodTrace || r.URL.Query().Has("token") {
		ctx.AbortWithStatus(http.StatusForbidden)
		return
	}
	sdk, err := docker.NewClientWithUser(ctx)
	if err != nil {
		self.JsonResponseWithError(ctx, err, http.StatusInternalServerError)
		return
	}
	sessionEnv, useCookie := ctx.Get(common.PluginSessionEnvKey)
	if useCookie && sessionEnv != sdk.DockerEnv.Name {
		ctx.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	requestCtx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(sdk.Ctx, cancel)
	defer stop()
	proxy, err := (logic.Plugin{}).Proxy(requestCtx, sdk, ctx.Param("pluginName"), ctx.Param("entryName"))
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted)) {
			ctx.AbortWithStatus(http.StatusNotFound)
			return
		}
		self.JsonResponseWithError(ctx, err, http.StatusInternalServerError)
		return
	}
	if !useCookie {
		common.SetPluginCookie(ctx, sdk.DockerEnv.Name)
	}
	proxy.ServeHTTP(ctx.Writer, r.WithContext(requestCtx))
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
