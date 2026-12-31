package common

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/donknap/dpanel/app/common/logic"
	"github.com/donknap/dpanel/app/common/logic/oauth"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/we7coreteam/w7-rangine-go/v2/src/http/middleware"
)

type AuthMiddleware struct {
	middleware.Abstract
}

var (
	ErrLogin          = function.ErrorMessage(define.ErrorMessageUserLogin)
	anonymousApiPaths = []string{
		"/common/user/login",
		"/common/user/create-founder",
		"/common/user/login-info",
		"/common/user/oauth/callback",
		"/pro/home/login-info",
		"/pro/user/reset-info",
		"/pro/passkey/auth",
		"/pro/passkey/verify-code",
	}
	founderApiPaths = []string{
		"/pro/passkey/save-setting",
		"/pro/passkey/prepare",
		"/pro/passkey/create",
		"/pro/passkey/get-list",
		"/pro/passkey/delete",
	}
)

func (self AuthMiddleware) Process(http *gin.Context) {
	currentUrlPath := http.Request.URL.Path
	apiPath := strings.TrimPrefix(currentUrlPath, function.RouterRootApi())
	if http.FullPath() == function.RouterPluginProxy() || function.InArray(anonymousApiPaths, apiPath) ||
		(!strings.HasPrefix(currentUrlPath, function.RouterRootApi()) &&
			!strings.HasPrefix(currentUrlPath, function.RouterRootWs()) &&
			!strings.HasPrefix(currentUrlPath, function.RouterRootPlugin()+"/")) {
		http.Next()
		return
	}

	var userInfo logic.UserInfo
	authToken := http.GetHeader(oauth.AuthTokenName)
	if authToken == "" {
		if cookie, err := http.Request.Cookie(oauth.AuthTokenName); err == nil && cookie.Value != "" {
			authToken = "Bearer " + cookie.Value
		}
	}
	if authToken == "" {
		if queryToken := http.Query("token"); queryToken != "" {
			authToken = "Bearer " + queryToken
		}
	}
	if authToken == "" {
		authToken = http.GetHeader("Authorization")
	}

	if authToken == "" {
		self.JsonResponseWithError(http, ErrLogin, 401)
		http.AbortWithStatus(401)
		return
	}
	authLog := slog.With("url", currentUrlPath, "peerAddr", http.Request.RemoteAddr, "reportedClientIP", http.ClientIP())
	authCode, ok := strings.CutPrefix(authToken, "Bearer ")
	if !ok {
		authLog.Debug("auth middleware", "reason", "authorization is not in Bearer format")
		self.JsonResponseWithError(http, ErrLogin, 401)
		http.AbortWithStatus(401)
		return
	}

	token, err := jwt.ParseWithClaims(authCode, &userInfo, func(t *jwt.Token) (interface{}, error) {
		var rsaKeyContent []byte
		if v, ok := storage.Cache.Get(storage.CacheKeyRsaKey); ok {
			rsaKeyContent = v.([]byte)
		}
		privateKey, err := function.RSAParsePrivateKey(rsaKeyContent)
		if err != nil {
			return nil, err
		}
		return &privateKey.PublicKey, nil
	}, jwt.WithValidMethods([]string{"RS512"}))
	if err != nil {
		reason := "JWT could not be parsed"
		switch {
		case errors.Is(err, jwt.ErrTokenMalformed):
			reason = "JWT is malformed"
		case errors.Is(err, jwt.ErrTokenSignatureInvalid):
			reason = "JWT signature is invalid"
		case errors.Is(err, jwt.ErrTokenExpired):
			reason = "JWT has expired"
		case errors.Is(err, jwt.ErrTokenNotValidYet):
			reason = "JWT is not valid yet"
		}
		authLog.Debug("auth middleware", "reason", reason)
		self.JsonResponseWithError(http, ErrLogin, 401)
		http.AbortWithStatus(401)
		return
	}

	if !token.Valid {
		authLog.Debug("auth middleware", "reason", "JWT is invalid")
		self.JsonResponseWithError(http, ErrLogin, 401)
		http.AbortWithStatus(401)
		return
	}

	issuedAt, err := token.Claims.GetIssuedAt()
	if err != nil {
		authLog.Debug("auth middleware", "reason", "JWT issued-at claim is invalid")
		self.JsonResponseWithError(http, ErrLogin, 401)
		http.AbortWithStatus(401)
		return
	}

	// Jwt 签发时间必须大于服务启动时间一致，如果签发时间小于启动时间则表示服务重启过，Jwt 全部失效
	if v, ok := storage.Cache.Get(storage.CacheKeyCommonServerStartTime); !ok || issuedAt == nil || issuedAt.Before(v.(time.Time)) {
		authLog.Debug("auth middleware", "reason", "JWT was issued before server start", "issuedAt", issuedAt, "serverStartedAt", v)
		self.JsonResponseWithError(http, ErrLogin, 401)
		http.AbortWithStatus(401)
		return
	}

	currentUser, err := new(logic.Setting).GetValueById(userInfo.UserId)
	if err != nil || currentUser.Value == nil || currentUser.GroupName != logic.SettingGroupUser || currentUser.Value.UserStatus == logic.SettingGroupUserStatusDisable {
		self.JsonResponseWithError(http, ErrLogin, 401)
		http.AbortWithStatus(401)
		return
	}

	var app *logic.OAuthApp
	if userInfo.AppId != "" {
		app, err = (logic.OAuthApp{}).GetClientById(userInfo.AppId)
		if err != nil || app.UserId != currentUser.ID {
			self.JsonResponseWithError(http, ErrLogin, 401)
			http.AbortWithStatus(401)
			return
		}
	}
	tokenId := (logic.User{}).GetTokenId(currentUser, logic.UserTokenOption{App: app})
	if subtle.ConstantTimeCompare([]byte(userInfo.ID), []byte(tokenId)) != 1 {
		self.JsonResponseWithError(http, ErrLogin, 401)
		http.AbortWithStatus(401)
		return
	}

	if app != nil {
		sdk, err := docker.NewClientWithUser(http)
		if err != nil {
			self.JsonResponseWithError(http, err, 500)
			http.AbortWithStatus(500)
			return
		}
		route, ok := strings.CutPrefix(http.FullPath(), function.RouterRootApi())
		if !ok || !app.Permission[sdk.DockerEnv.Name].AllowApi(route) {
			self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageUserNoPermission), 403)
			http.AbortWithStatus(403)
			return
		}
	} else if !userInfo.AutoLogin {
		v, _ := storage.Cache.Get(fmt.Sprintf(storage.CacheKeyCommonUserInfo, userInfo.UserId))
		if _, ok := v.(logic.UserInfo); !ok {
			authLog.Debug("auth middleware", "reason", "user session was not found", "userId", userInfo.UserId)
			self.JsonResponseWithError(http, ErrLogin, 401)
			http.AbortWithStatus(401)
			return
		}
	}
	userInfo.RoleIdentity = currentUser.Name

	if function.InArray(founderApiPaths, apiPath) && userInfo.RoleIdentity != logic.SettingGroupUserFounder {
		self.JsonResponseWithError(http, function.ErrorMessage(define.ErrorMessageUserNoPermission), 403)
		http.AbortWithStatus(403)
		return
	}
	userInfo.Fd = http.GetHeader("AuthorizationFd")
	http.Set("userInfo", userInfo)
	http.Next()
}
