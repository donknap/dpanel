package logic

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	dockerclient "github.com/docker/docker/client"
	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/dao"
	"github.com/donknap/dpanel/common/entity"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/tunnel"
	"github.com/donknap/dpanel/common/types/define"
	"gorm.io/datatypes"
	"gorm.io/gen"
	"gorm.io/gorm"
)

type Plugin struct{}

func (self Plugin) createOAuthApp(name string) (*accessor.OAuthApp, error) {
	founder, err := (User{}).GetFounderUser()
	if err != nil {
		return nil, err
	}
	secret := rand.Text()
	secretCiphertext, err := function.RSAEncode(secret)
	if err != nil {
		return nil, err
	}
	app := &accessor.OAuthApp{
		Name:   "plugin." + name,
		Id:     rand.Text(),
		Secret: secretCiphertext,
		UserId: founder.ID,
	}
	if err = (Setting{}).Save(&entity.Setting{
		GroupName: SettingGroupOauth,
		Name:      app.Name,
		Value:     &accessor.SettingValueOption{OAuthApp: app},
	}); err != nil {
		return nil, err
	}
	app.Secret = secret
	return app, nil
}

func (self Plugin) Proxy(ctx context.Context, sdk *docker.Client, pluginName, entryName string) (http.Handler, error) {
	if !function.IsSafeString(pluginName, function.StringRuleName) || !function.IsSafeString(entryName, function.StringRuleName) ||
		strings.ContainsAny(pluginName, "?#%;") || strings.ContainsAny(entryName, "?#%;") {
		return nil, gorm.ErrRecordNotFound
	}
	task, err := dao.Compose.WithContext(ctx).Where(dao.Compose.Name.Eq(pluginName)).Where(gen.Cond(
		datatypes.JSONQuery("setting").Equals(sdk.DockerEnv.GetComposeEnvName(), "dockerEnvName"),
	)...).First()
	if err != nil {
		return nil, err
	}
	if task.Name != pluginName || task.Setting == nil || task.Setting.Type != accessor.ComposeTypeStore || task.Setting.Store == nil {
		return nil, gorm.ErrRecordNotFound
	}
	store := task.Setting.Store
	if store.Name != define.StoreSystemPluginName || store.Type != define.StoreTypeDPanel || store.AppName != pluginName {
		return nil, gorm.ErrRecordNotFound
	}
	shop, err := (Store{}).NewByName(store.Name)
	if err != nil {
		return nil, err
	}
	app, err := shop.GetApp(store.AppName)
	if err != nil {
		return nil, err
	}
	if store.Type != app.Source.Setting.Type || store.Url != app.Source.Setting.Url {
		return nil, gorm.ErrRecordNotFound
	}
	version, err := app.GetVersion("")
	if err != nil {
		return nil, err
	}
	entry, _, ok := function.PluckArrayItemWalk(version.Entry, func(item accessor.StoreAppEntryItem) bool {
		return item.Name == entryName
	})
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	uri, err := url.Parse(entry.Url)
	if err != nil || uri.Hostname() == "" {
		return nil, gorm.ErrRecordNotFound
	}
	target := pluginTarget{client: sdk.Client, network: uri.Scheme}
	switch uri.Scheme {
	case "tcp":
		port, err := strconv.ParseUint(uri.Port(), 10, 16)
		if err != nil || port == 0 {
			return nil, gorm.ErrRecordNotFound
		}
		target.host = fmt.Sprintf("127.0.0.1:%d", port)
		target.address = target.host
	case "unix":
		// socat 会在同一个参数内解析地址分隔符和选项。
		if !path.IsAbs(uri.Path) || path.Clean(uri.Path) != uri.Path || strings.ContainsAny(uri.Path, ",:!\\\x00") {
			return nil, gorm.ErrRecordNotFound
		}
		target.host = "localhost"
		target.address = uri.Path
	default:
		return nil, gorm.ErrRecordNotFound
	}
	serviceName := uri.Hostname()
	containerList, err := sdk.ContainerList(ctx, container.ListOptions{
		Filters: filters.NewArgs(
			filters.Arg(docker.ContainerFilterLabel, define.ComposeLabelProject+"="+task.Name),
			filters.Arg(docker.ContainerFilterLabel, define.ComposeLabelService+"="+serviceName),
			filters.Arg(docker.ContainerFilterStatus, container.StateRunning),
		),
	})
	if err != nil {
		return nil, err
	}
	for _, item := range containerList {
		if item.Labels[define.ComposeLabelProject] != task.Name || item.Labels[define.ComposeLabelService] != serviceName ||
			item.State != container.StateRunning || strings.EqualFold(item.Labels["com.docker.compose.oneoff"], "true") {
			continue
		}
		if target.containerID != "" {
			return nil, fmt.Errorf("multiple running containers for plugin service %q", serviceName)
		}
		target.containerID = item.ID
	}
	if target.containerID == "" {
		return nil, fmt.Errorf("plugin service %q is not running", serviceName)
	}
	prefix := path.Join(function.RouterRootPlugin(), pluginName, entryName)
	return http.StripPrefix(prefix, &httputil.ReverseProxy{
		Transport: pluginTransport,
		Rewrite:   target.rewrite,
		ModifyResponse: func(response *http.Response) error {
			// 同一路径可能随面板切换到不同 Docker 环境，不能复用上一环境的响应。
			response.Header.Set("Cache-Control", "no-store")
			response.Header.Del("Set-Cookie")
			response.Header.Del("Clear-Site-Data")
			response.Header.Del("Service-Worker-Allowed")
			return nil
		},
	}), nil
}

type pluginTarget struct {
	client      *dockerclient.Client
	containerID string
	network     string
	address     string
	host        string
}

type pluginTargetKey struct{}

func (self pluginTarget) rewrite(request *httputil.ProxyRequest) {
	out := request.Out.WithContext(context.WithValue(request.Out.Context(), pluginTargetKey{}, self))
	request.Out = out
	// Transport 按 URL.Host 复用 Exec 连接；插件收到的 Host 仍是实际的容器内地址。
	out.URL.Scheme = "http"
	out.URL.User = nil
	out.URL.Host = fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%p/%s/%s/%s", self.client, self.containerID, self.network, self.address)))
	out.Host = self.host
	out.Header.Del("Authorization")
	out.Header.Del("X-DPanel-Authorization")
	out.Header.Del("AuthorizationFd")
	out.Header.Del("Cookie")
	out.Header.Del("Referer")
	if out.Header.Get("Origin") != "" {
		out.Header.Set("Origin", "http://"+self.host)
	}
}

var pluginTransport = &http.Transport{
	MaxIdleConns:          32,
	IdleConnTimeout:       30 * time.Second,
	ResponseHeaderTimeout: 2 * time.Minute,
	DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		target, ok := ctx.Value(pluginTargetKey{}).(pluginTarget)
		if !ok {
			return nil, errors.New("missing plugin proxy target")
		}
		t, err := tunnel.New(tunnel.WithContainer(target.client, target.containerID))
		if err != nil {
			return nil, err
		}
		defer t.Close()
		return t.DialContext(ctx, target.network, target.address)
	},
}
