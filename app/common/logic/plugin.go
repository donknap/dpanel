package logic

import (
	"context"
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
	dockerclient "github.com/docker/docker/client"
	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/dao"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/notice"
	"github.com/donknap/dpanel/common/service/tunnel"
	"github.com/donknap/dpanel/common/types/define"
	"gorm.io/datatypes"
	"gorm.io/gen"
	"gorm.io/gorm"
)

type Plugin struct{}

func (self Plugin) JoinPluginSocket() error {
	taskList, err := dao.Compose.Where(gen.Cond(
		datatypes.JSONQuery("setting").HasKey("store", "cap"),
	)...).Find()
	if err != nil {
		return fmt.Errorf("load plugin socket configuration: %w", err)
	}

	type socketTarget struct {
		projectName string
		serviceName string
	}
	targetMap := make(map[string]map[socketTarget]bool)
	for _, task := range taskList {
		if task.Setting == nil || !task.Setting.IsPlugin() {
			continue
		}
		store := task.Setting.Store
		if store.Type != define.StoreTypeDPanel || store.Url != define.StoreSystemPluginZipURL || store.AppName != task.Name {
			continue
		}
		for _, item := range store.Cap {
			if item.Name != define.StoreAppCapSocket {
				continue
			}
			composeEnvName := task.Setting.DockerEnvName
			if targetMap[composeEnvName] == nil {
				targetMap[composeEnvName] = make(map[socketTarget]bool)
			}
			for _, serviceName := range item.Service {
				targetMap[composeEnvName][socketTarget{projectName: task.Name, serviceName: serviceName}] = true
			}
		}
	}

	// 多个 Docker 连接可能共用 Compose 配置，容器 ID 只属于各自的连接。
	var joinErr error
	for envName, sdk := range notice.Monitor.Clients() {
		serviceMap := targetMap[sdk.DockerEnv.GetComposeEnvName()]
		if len(serviceMap) == 0 {
			continue
		}
		ctx, cancel := context.WithTimeout(sdk.Ctx, define.DockerConnectServerTimeout)
		containerList, err := sdk.ComposeContainerList(ctx, "")
		cancel()
		if err != nil {
			joinErr = errors.Join(joinErr, fmt.Errorf("list plugin containers in %s: %w", envName, err))
			continue
		}
		containerMap := make(map[socketTarget][]string)
		for _, item := range containerList {
			target := socketTarget{
				projectName: item.Labels[define.ComposeLabelProject],
				serviceName: item.Labels[define.ComposeLabelService],
			}
			if !serviceMap[target] || item.State != container.StateRunning || strings.EqualFold(item.Labels["com.docker.compose.oneoff"], "true") {
				continue
			}
			containerMap[target] = append(containerMap[target], item.ID)
		}
		for target, containerIDList := range containerMap {
			if len(containerIDList) > 1 {
				joinErr = errors.Join(joinErr, fmt.Errorf("multiple running containers for compose service %s/%s/%s", envName, target.projectName, target.serviceName))
				continue
			}
			if err := notice.Monitor.JoinSocket(envName, containerIDList[0]); err != nil {
				joinErr = errors.Join(joinErr, fmt.Errorf("join plugin socket %s/%s/%s: %w", envName, target.projectName, target.serviceName, err))
			}
		}
	}
	return joinErr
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
	if task.Name != pluginName || task.Setting == nil || !task.Setting.IsPlugin() {
		return nil, gorm.ErrRecordNotFound
	}
	store := task.Setting.Store
	if store.Type != define.StoreTypeDPanel || store.AppName != pluginName {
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
	containerList, err := sdk.ComposeContainerList(ctx, task.Name)
	if err != nil {
		return nil, err
	}
	for _, item := range containerList {
		if item.Labels[define.ComposeLabelService] != serviceName || item.State != container.StateRunning ||
			strings.EqualFold(item.Labels["com.docker.compose.oneoff"], "true") {
			continue
		}
		if target.containerID != "" {
			return nil, fmt.Errorf("multiple running containers for compose service %q", serviceName)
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
