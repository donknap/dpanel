package controller

import (
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/donknap/dpanel/app/common/logic"
	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/entity"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/service/ws"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/donknap/dpanel/common/types/event"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/patrickmn/go-cache"
	"github.com/we7coreteam/w7-rangine-go/v2/pkg/support/facade"
	"github.com/we7coreteam/w7-rangine-go/v2/src/http/controller"
)

type Setting struct {
	controller.Abstract
}

func (self Setting) Founder(http *gin.Context) {
	type ParamsValidate struct {
		Username    string `json:"username"`
		Password    string `json:"password"`
		NewPassword string `json:"newPassword"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	oldUser, err := logic.Setting{}.GetValue(logic.SettingGroupUser, logic.SettingGroupUserFounder)
	if err != nil {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageCommonDataNotFoundOrDeleted), 500)
		return
	}
	userLogic := logic.User{}
	if oldUser.Value.Password != userLogic.GetMd5Password(params.Password, oldUser.Value.Username, oldUser.Value.Salt) {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageUserUsernameOrPasswordError), 500)
		return
	}
	password := params.Password
	if params.NewPassword != "" {
		password = params.NewPassword
	}

	// 修改用户名
	if params.Username != "" {
		oldUser.Value.Username = params.Username
	}

	if params.NewPassword != "" || params.Username != "" {
		oldUser.Value.Salt = uuid.NewString()
		oldUser.Value.Password = userLogic.GetMd5Password(password, oldUser.Value.Username, oldUser.Value.Salt)
	}

	err = logic.Setting{}.Save(oldUser)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	if params.NewPassword != "" || params.Username != "" {
		logic.Plugin{}.RevokeUserProxy(oldUser.ID)
		ws.GetCollect().LeaveByUserId(oldUser.ID)
	}
	self.JsonSuccessResponse(http)
	return
}

func (self Setting) GetSetting(http *gin.Context) {
	type ParamsValidate struct {
		GroupName string `json:"groupName" binding:"required"`
		Name      string `json:"name" binding:"required"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	if params.GroupName == logic.SettingGroupSetting && params.Name == logic.SettingGroupSettingSystem {
		system, err := logic.Setting{}.GetSystem()
		if err != nil {
			self.JsonResponseWithError(http, err, 500)
			return
		}
		self.JsonResponseWithoutError(http, system)
		return
	}
	row, err := logic.Setting{}.GetValue(params.GroupName, params.Name)
	if err != nil {
		self.JsonResponseWithoutError(http, gin.H{})
		return
	}
	switch params.GroupName {
	case logic.SettingGroupUser:
		self.JsonResponseWithoutError(http, row.Value)
		return
	case logic.SettingGroupOauth:
		if row.Value.OAuthApp != nil {
			row.Value.OAuthApp.Secret = function.MaskSensitiveValue(row.Value.OAuthApp.Secret)
		}
		self.JsonResponseWithoutError(http, row.Value.OAuthApp)
		return
	}
	refValue := reflect.ValueOf(row.Value).Elem()
	refType := refValue.Type()

	var foundValue interface{}
	found := false

	for i := 0; i < refValue.NumField(); i++ {
		field := refType.Field(i)
		jsonTag := field.Tag.Get("json")
		tagValue := strings.Split(jsonTag, ",")[0]
		if tagValue == params.Name {
			foundValue = refValue.Field(i).Interface()
			found = true
			break
		}
	}
	if found {
		self.JsonResponseWithoutError(http, foundValue)
	} else {
		self.JsonResponseWithoutError(http, gin.H{})
	}
	return
}

func (self Setting) GetLoginSetting(http *gin.Context) {
	setting := logic.Setting{}.GetLoginSetting()
	self.JsonResponseWithoutError(http, setting)
}

func (self Setting) SaveConfig(http *gin.Context) {
	type ParamsValidate struct {
		System *struct {
			WelcomeTourFinish *bool `json:"welcomeTourFinish"`
		} `json:"system"`
		OAuthApp     *accessor.OAuthApp           `json:"oauthApp"`
		Theme        *accessor.ThemeConfig        `json:"theme"`
		Console      *accessor.ThemeConsoleConfig `json:"console"`
		Notification *accessor.Notification       `json:"notification"`
		Login        *accessor.Login              `json:"login"`
		TwoFa        *accessor.TwoFa              `json:"twoFa"`
		Menu         *accessor.Menu               `json:"menu"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}

	var oauthRow *entity.Setting
	if app := params.OAuthApp; app != nil {
		if err := app.Validate(); err != nil {
			self.JsonResponseWithError(http, err, 400)
			return
		}
		if function.IsSensitivePlaceholder(app.Secret) {
			oldApp, err := (logic.OAuthApp{}).GetByName(app.Name)
			if err != nil {
				self.JsonResponseWithError(http, err, 500)
				return
			}
			if oldApp.Id != app.Id || oldApp.Secret == "" {
				self.JsonResponseWithError(http, fmt.Errorf("invalid oauth client secret"), 400)
				return
			}
			app.Secret = oldApp.Secret
		} else if app.Secret != "" {
			secret, err := function.RSAEncode(app.Secret)
			if err != nil {
				self.JsonResponseWithError(http, err, 500)
				return
			}
			app.Secret = secret
		}
		oauthRow = &entity.Setting{
			GroupName: logic.SettingGroupOauth,
			Name:      app.Name,
			Value:     &accessor.SettingValueOption{OAuthApp: app},
		}
	}

	var settingRow *entity.Setting

	if params.Theme != nil {
		settingRow = &entity.Setting{
			GroupName: logic.SettingGroupSetting,
			Name:      logic.SettingGroupSettingThemeConfig,
			Value: &accessor.SettingValueOption{
				ThemeConfig: params.Theme,
			},
		}
	}

	if params.Console != nil {
		settingRow = &entity.Setting{
			GroupName: logic.SettingGroupSetting,
			Name:      logic.SettingGroupSettingThemeConsoleConfig,
			Value: &accessor.SettingValueOption{
				ThemeConsoleConfig: params.Console,
			},
		}
	}

	if params.Notification != nil {
		settingRow = &entity.Setting{
			GroupName: logic.SettingGroupSetting,
			Name:      logic.SettingGroupSettingNotification,
			Value: &accessor.SettingValueOption{
				Notification: params.Notification,
			},
		}
	}

	if params.Login != nil {
		if params.Login.SystemEntrance != nil {
			systemEntrance := params.Login.SystemEntrance
			var entrance *string
			if params.Login.SystemEntrance.Entrance != nil {
				normalized := strings.Trim(*params.Login.SystemEntrance.Entrance, "/")
				entrance = &normalized
			}
			params.Login.SystemEntrance = &accessor.SystemEntrance{
				Entrance: entrance,
				Enable:   systemEntrance.Enable,
			}
		}
		settingRow = &entity.Setting{
			GroupName: logic.SettingGroupSetting,
			Name:      logic.SettingGroupSettingLogin,
			Value: &accessor.SettingValueOption{
				Login: params.Login,
			},
		}
		// 清空登录缓存
		for key, _ := range storage.Cache.Items() {
			if strings.HasPrefix(key, "login:failed") {
				storage.Cache.Delete(key)
			}
		}
	}

	if params.Menu != nil {
		settingRow = &entity.Setting{
			GroupName: logic.SettingGroupSetting,
			Name:      logic.SettingGroupSettingMenu,
			Value: &accessor.SettingValueOption{
				Menu: params.Menu,
			},
		}
	}

	var systemRow *entity.Setting
	if params.System != nil && params.System.WelcomeTourFinish != nil {
		system, err := logic.Setting{}.GetSystem()
		if err != nil {
			self.JsonResponseWithError(http, err, 500)
			return
		}
		system.WelcomeTourFinish = *params.System.WelcomeTourFinish
		systemRow = &entity.Setting{
			GroupName: logic.SettingGroupSetting,
			Name:      logic.SettingGroupSettingSystem,
			Value: &accessor.SettingValueOption{
				System: &system,
			},
		}
	}

	for _, row := range []*entity.Setting{oauthRow, settingRow, systemRow} {
		if row == nil {
			continue
		}
		if err := (logic.Setting{}).Save(row); err != nil {
			self.JsonResponseWithError(http, err, 500)
			return
		}
		facade.GetEvent().Publish(event.SettingSaveEvent, event.SettingPayload{
			GroupName: row.GroupName,
			Name:      row.Name,
		})
	}

	self.JsonSuccessResponse(http)
	return
}

func (self Setting) Delete(http *gin.Context) {
	type ParamsValidate struct {
		GroupName string `json:"groupName" binding:"required"`
		Name      string `json:"name" binding:"required"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	err := logic.Setting{}.Delete(params.GroupName, params.Name)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	self.JsonSuccessResponse(http)
	return
}

func (self Home) NotificationEmailTest(http *gin.Context) {
	type ParamsValidate struct {
		EmailServer *accessor.NotificationEmailServer `json:"emailServer" binding:"required"`
		Target      string                            `json:"target" binding:"omitempty,email"`
		Subject     string                            `json:"subject" binding:"required"`
		Content     string                            `json:"content" binding:"required"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	if params.Target == "" {
		params.Target = params.EmailServer.Email
	}
	err := logic.Notice{}.Send(params.EmailServer, params.Target, params.Subject, params.Content)
	if err != nil {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageSettingBasicEmailInvalid, err.Error()), 500)
		return
	}
	self.JsonSuccessResponse(http)
}

func (self Home) Notification(http *gin.Context) {
	type ParamsValidate struct {
		Channel string `json:"channel"`
		Subject string `json:"subject"`
		Content string `json:"content" binding:"required"`
		Target  string `json:"target" binding:"required"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	setting := accessor.Notification{}
	logic.Setting{}.GetByKey(logic.SettingGroupSetting, logic.SettingGroupSettingNotification, &setting)

	if params.Subject == "" {
		params.Subject = "DPanel Notification"
	}

	if params.Channel == "email" {
		err := logic.Notice{}.Send(setting.EmailServer, params.Target, params.Subject, params.Content)
		if err != nil {
			self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageSettingBasicEmailInvalid, err.Error()), 500)
			return
		}
	}
	self.JsonSuccessResponse(http)
}

func (self Home) Cache(http *gin.Context) {
	type ParamsValidate struct {
		Key   string `json:"key" binding:"required"`
		Value string `json:"value"`
		Keep  int    `json:"keep"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}

	cacheKey := fmt.Sprintf(storage.CacheKeyConsoleData, params.Key)
	if params.Value == "" {
		v, ok := storage.Cache.Get(cacheKey)
		self.JsonResponseWithoutError(http, gin.H{
			"value": v,
			"found": ok,
		})
		return
	}

	exp := cache.DefaultExpiration
	if params.Keep > -1 {
		exp = time.Duration(params.Keep) * time.Second
	}
	storage.Cache.Set(cacheKey, params.Value, exp)

	self.JsonResponseWithoutError(http, gin.H{
		"value": params.Value,
		"found": true,
	})
	return
}
