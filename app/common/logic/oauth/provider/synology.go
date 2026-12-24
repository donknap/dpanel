package provider

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/donknap/dpanel/app/common/logic/oauth"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/exec/local"
)

type Synology struct {
	oauth.AuthorizationServer
}

const synologyCallbackPath = "/dpanel/ui/user/oauth/callback/synology"

// 限制公开授权入口同时启动的 CGI 数量。
var synologyAuthSlot = make(chan struct{}, 4)

func (Synology) Item() (oauth.Item, bool) { return oauth.Item{}, false }

func (Synology) SessionID() *http.Cookie { return nil }

func (self Synology) Authorize(request *http.Request) (*oauth.AuthorizeResult, error) {
	identity, err := self.getIdentity(request)
	if err == nil && !identity.IsAdmin {
		err = errors.New("not_administrator")
	}
	if err != nil {
		slog.Info("synology login denied", "reason", err)
		return &oauth.AuthorizeResult{RedirectURL: function.RouterUri("/dpanel/ui/user/login")}, nil
	}
	return self.IssueCode(identity)
}

func (self Synology) getIdentity(request *http.Request) (*oauth.Identity, error) {
	if runtime.GOOS != "linux" || os.Getenv("SYNOPKG_PKGNAME") != "dpanel" {
		return nil, errors.New("not_synology_package")
	}
	// 桌面入口是浏览器导航，不接受跨站页面代发的授权请求。
	if request.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return nil, errors.New("cross_site")
	}
	if mode := request.Header.Get("Sec-Fetch-Mode"); mode != "" && mode != "navigate" {
		return nil, errors.New("not_navigation")
	}
	cookie := strings.Join(request.Header.Values("Cookie"), "; ")
	if cookie == "" {
		return nil, errors.New("missing_cookie")
	}
	remote, _, err := net.SplitHostPort(request.RemoteAddr)
	localAddr, ok := request.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	if err != nil || net.ParseIP(remote) == nil || !ok || localAddr.IP == nil {
		return nil, errors.New("connection_address")
	}
	// 只传 CGI 所需的上下文，地址取自连接而非可伪造的转发头。
	env := []string{
		"HTTP_COOKIE=" + cookie, "REMOTE_ADDR=" + remote, "SERVER_ADDR=" + localAddr.IP.String(),
		"SERVER_PORT=" + strconv.Itoa(localAddr.Port), "REQUEST_METHOD=" + request.Method,
		"HTTP_USER_AGENT=" + request.UserAgent(), "SERVER_PROTOCOL=" + request.Proto,
	}
	if request.TLS != nil {
		env = append(env, "HTTPS=on")
	}
	query, err := url.ParseQuery(request.URL.RawQuery)
	if err != nil {
		return nil, errors.New("invalid_synology_query")
	}
	if tokenList, ok := query["k"]; ok {
		// 严格 Base64 解码仍会忽略换行，必须提前拒绝。
		if len(tokenList) != 1 || tokenList[0] == "" || strings.ContainsAny(tokenList[0], "\r\n") {
			return nil, errors.New("invalid_synology_token")
		}
		tokenBytes, err := base64.RawURLEncoding.Strict().DecodeString(tokenList[0])
		token := string(tokenBytes)
		if err != nil || !utf8.ValidString(token) || strings.IndexFunc(token, unicode.IsControl) >= 0 {
			return nil, errors.New("invalid_synology_token")
		}
		env = append(env, "HTTP_X_SYNO_TOKEN="+token)
	}
	select {
	case synologyAuthSlot <- struct{}{}:
		defer func() { <-synologyAuthSlot }()
	default:
		return nil, errors.New("busy")
	}
	ctx, cancel := context.WithTimeout(request.Context(), 5*time.Second)
	defer cancel()
	output, err := local.RunWithStdout(
		local.WithCommandName("/usr/syno/synoman/webman/modules/authenticate.cgi"),
		local.WithEnv(env),
		local.WithQuiet(),
		local.WithCtx(ctx),
		local.WithIndependentProcessGroup(),
		local.WithKillProcessGroupOnCancel(),
	)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("synology authentication: %w", ctx.Err())
		}
		// 不回显 CGI 的 stdout/stderr，其中可能包含会话信息。
		return nil, fmt.Errorf("synology authentication: %w", err)
	}
	username := strings.TrimSuffix(strings.TrimSuffix(string(output), "\n"), "\r")
	if username == "" || strings.IndexFunc(username, unicode.IsControl) >= 0 {
		return nil, errors.New("unverified_session")
	}
	account, err := user.Lookup(username)
	if err != nil {
		return nil, errors.New("account_lookup")
	}
	group, err := user.LookupGroup("administrators")
	if err != nil {
		return nil, errors.New("admin_group_lookup")
	}
	groupList, err := account.GroupIds()
	if err != nil {
		return nil, errors.New("group_lookup")
	}
	return &oauth.Identity{Username: username, IsAdmin: slices.Contains(groupList, group.Gid)}, nil
}
