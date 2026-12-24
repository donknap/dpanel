package oauth

import (
	"net/http"
	"time"
)

const (
	GrantAuthorizationCode = "authorization_code"
	GrantClientCredentials = "client_credentials"

	ProviderFnnas    = "fnnas"
	ProviderGithub   = "github"
	ProviderPasskey  = "passkey"
	ProviderSynology = "synology"

	AuthTokenName = "X-DPanel-Authorization"
	SessionTTL    = 10 * time.Minute
)

// Provider 适配不同来源的登录流程，最终取得 DPanel 的 Access Token。
type Provider interface {
	// Item 提供登录入口信息，返回 false 时不在 DPanel 登录页面展示。
	// 例如飞牛、群晖由系统桌面直接发起登录，无需用户选择登录方式。
	Item() (Item, bool)

	// SessionID 返回临时会话 Cookie 配置，不需要绑定浏览器时返回 nil。
	SessionID() *http.Cookie

	// Authorize 发起授权并返回浏览器跳转地址。
	// 对于未提供标准 OAuth 授权能力的系统，如飞牛、群晖，
	// 由 DPanel 使用其原生方式验证身份，生成一次性 Code，并跳转至前端回调地址。
	// 对于已提供 OAuth 授权能力的第三方，可直接使用其授权地址。
	Authorize(request *http.Request) (*AuthorizeResult, error)

	// Exchange 用授权码换取面板会话。飞牛、群晖共用 AuthorizationServer，其他来源自行兑换。
	Exchange(option ExchangeOption) (string, error)
}

type Item struct {
	Provider     string `json:"provider"`
	Name         string `json:"name"`
	AuthorizeURL string `json:"authorizeUrl"`
}

type AuthorizeResult struct {
	RedirectURL string
	// 需要绑定浏览器时由 Provider 生成，仅通过临时 Cookie 传递。
	SessionID string `json:"-"`
}

type ExchangeOption struct {
	Code        string
	State       string
	SessionID   string `json:"-"`
	RedirectURI string
	AutoLogin   bool
}

type Identity struct {
	Username string
	IsAdmin  bool
}

type Code struct {
	Provider    string
	State       string
	RedirectURI string
	Identity
}

type PasskeyCode struct {
	UserID    int32
	ExpiresAt time.Time
}
