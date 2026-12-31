package oauth

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sync"
	"time"

	"github.com/donknap/dpanel/app/common/logic"
	"github.com/donknap/dpanel/common/entity"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// AuthorizationServer 供没有独立授权服务器的 Provider 签发和兑换面板授权码。
type AuthorizationServer struct {
	Provider    string
	RedirectURI string
}

var oauthCodeLock sync.Mutex

// IssueCode 为已验证的身份签发一次性授权码，返回携带 code 和 state 的回调地址。
func (self AuthorizationServer) IssueCode(identity *Identity) (*AuthorizeResult, error) {
	if self.Provider == "" || self.RedirectURI == "" || identity == nil || identity.Username == "" {
		return nil, function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	state := uuid.NewString()
	code := uuid.NewString()
	storage.Cache.Set(fmt.Sprintf(storage.CacheKeyOauthCode, code), &Code{
		Provider:    self.Provider,
		RedirectURI: self.RedirectURI,
		State:       state,
		Identity:    *identity,
	}, time.Minute)
	return &AuthorizeResult{
		RedirectURL: self.RedirectURI + "?" + url.Values{"code": {code}, "state": {state}}.Encode(),
	}, nil
}

func (self AuthorizationServer) Exchange(option ExchangeOption) (string, error) {
	if option.RedirectURI != "" && option.RedirectURI != self.RedirectURI {
		if self.Provider == ProviderSynology {
			slog.Info("synology login denied", "reason", "invalid_grant")
		}
		return "", function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	founder, err := self.VerifyCode(option.Code, option.State, self.RedirectURI)
	if err != nil {
		if self.Provider == ProviderSynology && errors.Is(err, function.ErrorMessage(define.ErrorMessageUserLogin)) {
			slog.Info("synology login denied", "reason", "invalid_grant")
		}
		if function.IsErrorMessage(err) && !errors.Is(err, function.ErrorMessage(define.ErrorMessageOauthAdminRequired)) {
			return "", function.ErrorMessage(define.ErrorMessageUserLogin)
		}
		return "", err
	}
	token, err := (logic.User{}).GetUserOauthToken(founder, logic.UserTokenOption{})
	if err != nil {
		return "", err
	}
	if self.Provider == ProviderSynology {
		slog.Info("synology login succeeded")
	}
	return token, nil
}

// VerifyCode 供登录回调和 Token 接口共同消费授权码。Token 接口从授权记录取得 Provider，
// 登录回调还必须匹配当前选中的 Provider。
func (self AuthorizationServer) VerifyCode(code, state, redirectURI string) (*entity.Setting, error) {
	// 缓存按 TTL 判断过期，读取、核验和删除必须互斥，避免同一授权码并发兑换。
	oauthCodeLock.Lock()
	defer oauthCodeLock.Unlock()
	key := fmt.Sprintf(storage.CacheKeyOauthCode, code)
	item, _ := storage.Cache.Get(key)
	grant, ok := item.(*Code)
	if !ok || grant.State != state || grant.RedirectURI != redirectURI {
		return nil, function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	if grant.Provider != ProviderFnnas && grant.Provider != ProviderSynology {
		return nil, function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	if self.Provider != "" && self.Provider != grant.Provider {
		return nil, function.ErrorMessage(define.ErrorMessageUserLogin)
	}
	var founder *entity.Setting
	var err error
	if !grant.IsAdmin {
		err = function.ErrorMessage(define.ErrorMessageOauthAdminRequired)
	} else {
		founder, err = (logic.User{}).GetFounderUser()
		if errors.Is(err, gorm.ErrRecordNotFound) {
			founder, err = (logic.User{}).CreateFounderUser(grant.Username, uuid.NewString())
		}
		// 飞牛在面板用户读取或创建失败时允许在有效期内重试。
		if err != nil && grant.Provider == ProviderFnnas {
			return nil, err
		}
	}
	storage.Cache.Delete(key)
	return founder, err
}
