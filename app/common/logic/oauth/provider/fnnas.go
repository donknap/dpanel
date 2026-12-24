package provider

import (
	"errors"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/donknap/dpanel/app/common/logic/oauth"
)

const fnnasCallbackPath = "/dpanel/ui/user/oauth/callback/fnnas"

type Fnnas struct {
	oauth.AuthorizationServer
}

func (self Fnnas) Item() (oauth.Item, bool) {
	// 飞牛从系统桌面发起登录，不在面板登录页展示入口。
	return oauth.Item{}, false
}

func (self Fnnas) SessionID() *http.Cookie {
	return nil
}

// Authorize 入口地址： /app/dpanel/dpanel/api/common/user/oauth/authorize?provider=fnnas&response_type=code&client_id=dpanel
func (self Fnnas) Authorize(request *http.Request) (*oauth.AuthorizeResult, error) {
	if os.Getenv("DP_RUN_IN_FNNAS") != "1" {
		return nil, errors.New("fnnas oauth is not enabled")
	}
	query := request.URL.Query()
	if responseType := query.Get("response_type"); responseType != "" && responseType != "code" {
		return nil, errors.New("oauth response type is invalid")
	}
	if clientID := query.Get("client_id"); clientID != "" && clientID != "dpanel" {
		return nil, errors.New("oauth client id is invalid")
	}
	if query.Get("redirect_uri") != "" || query.Get("state") != "" {
		return nil, errors.New("oauth request is invalid")
	}
	identity, err := self.getIdentity(request)
	if err != nil {
		return nil, err
	}
	return self.IssueCode(identity)
}

func (self Fnnas) getIdentity(request *http.Request) (*oauth.Identity, error) {
	if _, _, err := net.SplitHostPort(request.RemoteAddr); err == nil {
		return nil, errors.New("fnnas authorize only supports unix socket requests")
	}
	username := request.Header.Get("X-Trim-Username")
	adminHeader := request.Header.Get("X-Trim-Isadmin")
	if request.Header.Get("X-Trim-Userid") == "" || username == "" || adminHeader == "" {
		return nil, errors.New("fnnas user header is empty")
	}
	isAdmin, err := strconv.ParseBool(strings.TrimSpace(adminHeader))
	if err != nil {
		return nil, errors.New("fnnas user isadmin header is invalid")
	}
	return &oauth.Identity{Username: username, IsAdmin: isAdmin}, nil
}
