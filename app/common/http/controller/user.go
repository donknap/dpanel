package controller

import (
	"log/slog"
	http2 "net/http"
	"strings"

	"github.com/donknap/dpanel/app/common/logic"
	"github.com/donknap/dpanel/app/common/logic/oauth"
	"github.com/donknap/dpanel/app/common/logic/oauth/provider"
	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/family"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/types"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/gin-gonic/gin"
	"github.com/pquerna/otp/totp"
	"github.com/we7coreteam/w7-rangine-go/v2/pkg/support/facade"
	"github.com/we7coreteam/w7-rangine-go/v2/src/http/controller"
)

type User struct {
	controller.Abstract
}

func (self User) Login(http *gin.Context) {
	type ParamsValidate struct {
		Username  string `json:"username" binding:"required"`
		Password  string `json:"password" binding:"required"`
		AutoLogin bool   `json:"autoLogin"`
		Code      string `json:"code"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}

	var code string
	var err error

	if err = new(logic.User).CheckLock(params.Username); err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}

	defer func() {
		logic.User{}.Lock(params.Username, code == "")
	}()

	currentUser, err := logic.User{}.GetUserByUsername(params.Username)
	if err != nil {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageUserUsernameOrPasswordError), 500)
		return
	}
	if currentUser.Value.Password == "" {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageUserUsernameOrPasswordError), 500)
		return
	}

	if currentUser.Value.UserStatus == logic.SettingGroupUserStatusDisable {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageUserDisable), 500)
		return
	}

	if !function.InArray((family.Provider{}).Feature(), types.FeatureFamilyEe) && currentUser.Name != logic.SettingGroupUserFounder {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageUserDisable), 500)
		return
	}

	password := logic.User{}.GetMd5Password(params.Password, currentUser.Value.Username, currentUser.Value.Salt)
	if params.Username == currentUser.Value.Username && currentUser.Value.Password == password {
		if !function.InArray((family.Provider{}).Feature(), types.FeatureFamilyCe) {
			twoFa := accessor.TwoFa{}
			exists := logic.Setting{}.GetByKey(logic.SettingGroupSetting, logic.SettingGroupSettingTwoFa, &twoFa)
			if exists && twoFa.Enable {
				if params.Code == "" {
					self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageUserTwoFaEmpty), 500)
					return
				}
				if !totp.Validate(params.Code, twoFa.Secret) {
					self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageUserTwoFaNotCorrect), 500)
					return
				}
			}
		}
		code, err = logic.User{}.GetUserOauthToken(currentUser, logic.UserTokenOption{AutoLogin: params.AutoLogin})
		if err != nil {
			self.JsonResponseWithError(http, err, 500)
			return
		}
		redirect := "/home/overview"
		loginSetting := accessor.Login{}
		if ok := (logic.Setting{}).GetByKey(logic.SettingGroupSetting, logic.SettingGroupSettingLogin, &loginSetting); ok && loginSetting.DefaultRedirect != "" {
			redirect = loginSetting.DefaultRedirect
		}
		self.JsonResponseWithoutError(http, gin.H{
			"accessToken": code,
			"redirect":    redirect,
		})
		return
	} else {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageUserUsernameOrPasswordError), 500)
		return
	}
}

func (self User) GetUserInfo(http *gin.Context) {
	result := gin.H{
		"menu":      make([]string, 0),
		"themeUser": make(map[string]string),
		"locale":    make([]string, 0),
	}

	data, exists := http.Get("userInfo")
	if !exists {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageUserLogin), 401)
		http.AbortWithStatus(401)
		return
	}
	result["user"] = data.(logic.UserInfo)

	feature := make([]string, 0)

	if facade.GetConfig().GetString("app.env") == define.PanelAppEnvLite {
		feature = append(feature, types.FeatureVersionEnvLite)
	} else {
		feature = append(feature, types.FeatureVersionEnvStandard)
	}

	if docker.Sdk.DockerEnv.IsDefault() {
		feature = append(feature, types.FeatureDockerEnvLocal)
	}

	if info, err := docker.Sdk.Client.Info(docker.Sdk.Ctx); err == nil && info.Swarm.ControlAvailable {
		feature = append(feature, types.FeatureSwarmManage)
	}

	result["feature"] = append(feature, family.Provider{}.Feature()...)

	themeConfig := accessor.ThemeConfig{}
	logic.Setting{}.GetByKey(logic.SettingGroupSetting, logic.SettingGroupSettingThemeConfig, &themeConfig)
	result["theme"] = themeConfig

	if v, ok := storage.Cache.Get(storage.CacheKeySettingLocale); ok {
		result["locale"] = v.([]string)
	}
	self.JsonResponseWithoutError(http, result)
	return
}

func (self User) LoginInfo(http *gin.Context) {
	result := gin.H{
		"showRegister":  false,
		"showBuildName": false,
		"family":        facade.GetConfig().GetString("app.env"),
		"feature":       family.Provider{}.Feature(),
		"appName":       facade.GetConfig().GetString("app.name"),
	}
	dpanelInfo := logic.Setting{}.GetDPanelInfo()
	if dpanelInfo.RunIn == types.DPanelRunInContainer && dpanelInfo.ContainerInfo.ContainerJSONBase == nil {
		result["showBuildName"] = true
	}
	_, err := logic.Setting{}.GetValue(logic.SettingGroupUser, logic.SettingGroupUserFounder)
	if err != nil {
		result["showRegister"] = true
	}
	theme := accessor.ThemeConfig{}
	logic.Setting{}.GetByKey(logic.SettingGroupSetting, logic.SettingGroupSettingThemeConfig, &theme)
	result["theme"] = theme
	self.JsonResponseWithoutError(http, result)
	return
}

func (self User) CreateFounder(http *gin.Context) {
	type ParamsValidate struct {
		Username        string `json:"username" binding:"required"`
		Password        string `json:"password"`
		ConfirmPassword string `json:"confirmPassword"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	founder, _ := logic.Setting{}.GetValue(logic.SettingGroupUser, logic.SettingGroupUserFounder)
	if founder != nil {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageUserFounderExists), 500)
		return
	}
	if params.Password != params.ConfirmPassword {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageUserPasswordConfirmFailed), 500)
		return
	}

	if (logic.User{}.GetBuiltInPublicUsername()) == params.Username {
		self.JsonResponseWithServerError(http, function.ErrorMessage(define.ErrorMessageUserFounderExists))
		return
	}

	if _, err := (logic.User{}).CreateFounderUser(params.Username, params.Password); err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	self.JsonSuccessResponse(http)
	return
}

func (self User) OauthCallback(http *gin.Context) {
	http.Header("Cache-Control", "no-store")
	type ParamsValidate struct {
		Provider    string `json:"provider"`
		Code        string `json:"code" binding:"required"`
		State       string `json:"state"`
		RedirectURI string `json:"redirect_uri"`
		RedirectUri string `json:"redirectUri"`
		AutoLogin   bool   `json:"autoLogin"`
	}
	params := ParamsValidate{}
	if !self.Validate(http, &params) {
		return
	}
	if params.RedirectURI == "" {
		params.RedirectURI = params.RedirectUri
	}
	if params.Provider == "" {
		params.Provider = oauth.ProviderFnnas
	}
	slog.Debug("oauth callback",
		"provider", params.Provider,
		"codeEmpty", params.Code == "",
		"stateEmpty", params.State == "",
		"redirectURIEmpty", params.RedirectURI == "",
	)

	driver, err := provider.New(params.Provider)
	if err != nil {
		self.JsonResponseWithServerError(http, err)
		return
	}
	option := oauth.ExchangeOption{
		Code:        params.Code,
		State:       params.State,
		RedirectURI: params.RedirectURI,
		AutoLogin:   params.AutoLogin,
	}
	if cookie := driver.SessionID(); cookie != nil {
		if session, err := http.Request.Cookie(cookie.Name); err == nil {
			option.SessionID = session.Value
			cookie.Path = http.Request.URL.EscapedPath()
			cookie.MaxAge = -1
			cookie.Secure = http.Request.TLS != nil || strings.EqualFold(http.GetHeader("X-Forwarded-Proto"), "https")
			http2.SetCookie(http.Writer, cookie)
		}
	}
	accessToken, err := driver.Exchange(option)
	if err != nil {
		if !function.IsErrorMessage(err) {
			self.JsonResponseWithServerError(http, err)
			return
		}
		self.JsonResponseWithError(http, err, 403)
		return
	}
	self.JsonResponseWithoutError(http, gin.H{
		"accessToken": accessToken,
	})
	return
}
