package controller

import (
	"errors"
	"log/slog"
	http2 "net/http"
	"net/url"
	"strings"

	"github.com/donknap/dpanel/app/common/logic"
	"github.com/donknap/dpanel/app/common/logic/oauth"
	"github.com/donknap/dpanel/app/common/logic/oauth/provider"
	"github.com/donknap/dpanel/common/entity"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/gin-gonic/gin"
	"github.com/we7coreteam/w7-rangine-go/v2/src/http/controller"
)

type Oauth struct {
	controller.Abstract
}

func (self Oauth) ProviderList(http *gin.Context) {
	result := provider.GetList()
	self.JsonResponseWithoutError(http, gin.H{
		"list": result,
	})
	return
}

func (self Oauth) Authorize(http *gin.Context) {
	http.Header("Cache-Control", "no-store")
	http.Header("Referrer-Policy", "no-referrer")
	providerName := http.Query("provider")
	driver, err := provider.New(providerName)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	result, err := driver.Authorize(http.Request)
	if err != nil {
		self.JsonResponseWithError(http, err, 500)
		return
	}
	if cookie := driver.SessionID(); cookie != nil {
		cookie.Value = result.SessionID
		cookie.Path = (&url.URL{Path: function.RouterApiUri("/common/user/oauth/callback")}).EscapedPath()
		cookie.Secure = http.Request.TLS != nil || strings.EqualFold(http.GetHeader("X-Forwarded-Proto"), "https")
		if err := cookie.Valid(); err != nil {
			self.JsonResponseWithServerError(http, err)
			return
		}
		http2.SetCookie(http.Writer, cookie)
	}
	slog.Debug("oauth authorize redirect", "provider", providerName, "callbackURLGenerated", result.RedirectURL != "")
	http.Redirect(http2.StatusFound, result.RedirectURL)
}

func (self Oauth) Token(http *gin.Context) {
	http.Header("Cache-Control", "no-store")
	http.Header("Pragma", "no-cache")
	http.Request.Body = http2.MaxBytesReader(http.Writer, http.Request.Body, 64<<10)
	if http.ContentType() != gin.MIMEPOSTForm || http.Request.ParseForm() != nil {
		http.AbortWithStatusJSON(400, gin.H{"error": "invalid_request"})
		return
	}
	form := http.Request.PostForm
	for _, values := range form {
		if len(values) != 1 {
			http.AbortWithStatusJSON(400, gin.H{"error": "invalid_request"})
			return
		}
	}
	if form.Has("client_id") || form.Has("client_secret") || len(http.Request.Header.Values("Authorization")) > 1 {
		http.AbortWithStatusJSON(400, gin.H{"error": "invalid_request"})
		return
	}
	if form.Get("scope") != "" {
		http.AbortWithStatusJSON(400, gin.H{"error": "invalid_scope"})
		return
	}
	var user *entity.Setting
	var tokenOption logic.UserTokenOption
	var err error
	grantType := form.Get("grant_type")
	switch grantType {
	case oauth.GrantClientCredentials:
		clientID, clientSecret, ok := http.Request.BasicAuth()
		if !ok {
			err = function.ErrorMessage(define.ErrorMessageUserLogin)
		} else {
			user, err = (logic.OAuthApp{}).Verify(clientID, clientSecret)
			tokenOption.AppId = clientID
		}
	case oauth.GrantAuthorizationCode:
		code, state, redirectURI := form.Get("code"), form.Get("state"), form.Get("redirect_uri")
		if code == "" || state == "" || redirectURI == "" || http.GetHeader("Authorization") != "" {
			http.AbortWithStatusJSON(400, gin.H{"error": "invalid_request"})
			return
		}
		user, err = (oauth.AuthorizationServer{}).VerifyCode(code, state, redirectURI)
	case "":
		http.AbortWithStatusJSON(400, gin.H{"error": "invalid_request"})
		return
	default:
		http.AbortWithStatusJSON(400, gin.H{"error": "unsupported_grant_type"})
		return
	}

	if err != nil {
		switch {
		case !function.IsErrorMessage(err):
			slog.Error("verify oauth grant", "grantType", grantType, "error", err)
			http.AbortWithStatusJSON(500, gin.H{"error": "server_error"})
		case grantType == oauth.GrantClientCredentials:
			http.Header("WWW-Authenticate", `Basic realm="DPanel"`)
			http.AbortWithStatusJSON(401, gin.H{"error": "invalid_client"})
		case errors.Is(err, function.ErrorMessage(define.ErrorMessageOauthAdminRequired)):
			http.AbortWithStatusJSON(400, gin.H{"error": "invalid_grant", "error_description": define.ErrorMessageOauthAdminRequired})
		default:
			http.AbortWithStatusJSON(400, gin.H{"error": "invalid_grant"})
		}
		return
	}
	accessToken, err := (logic.User{}).GetUserOauthToken(user, false, tokenOption)
	if err != nil {
		slog.Error("sign oauth token", "error", err)
		http.AbortWithStatusJSON(500, gin.H{"error": "server_error"})
		return
	}
	http.JSON(200, gin.H{"access_token": accessToken, "token_type": "Bearer"})
}
