package logic

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"path"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	dockerclient "github.com/docker/docker/client"
	"github.com/donknap/dpanel/common/accessor"
	"github.com/donknap/dpanel/common/dao"
	"github.com/donknap/dpanel/common/entity"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/compose"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/notice"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/service/tunnel"
	containerdriver "github.com/donknap/dpanel/common/service/tunnel/driver/container"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/we7coreteam/w7-rangine-go/v2/pkg/support/facade"
	"gorm.io/datatypes"
	"gorm.io/gen"
	"gorm.io/gorm"
)

type Plugin struct{}

const (
	pluginTunnelName = "plugin:%s:%s"
	pluginRunDir     = "/run/dpanel"
	pluginTunnelLock = "plugin:tunnel:"
)

// InitTunnel 只在环境首次连通时加载，重连时由监控用新 SDK 恢复已注册的任务。
func (self Plugin) InitTunnel(ctx context.Context, sdk *docker.Client) error {
	// 避免初始化的旧快照覆盖同一环境刚部署的配置。
	lock := storage.NewMutex(pluginTunnelLock + sdk.Name)
	lock.Lock()
	defer lock.Unlock()
	taskList, err := dao.Compose.WithContext(ctx).Where(gen.Cond(
		datatypes.JSONQuery("setting").Equals(define.StoreSystemPluginName, "store", "name"),
		datatypes.JSONQuery("setting").Equals(sdk.DockerEnv.GetComposeEnvName(), "dockerEnvName"),
	)...).Find()
	if err != nil {
		return fmt.Errorf("load plugin tunnel configuration: %w", err)
	}
	if len(taskList) == 0 {
		return nil
	}
	listCtx, cancel := context.WithTimeout(ctx, define.DockerConnectServerTimeout)
	defer cancel()
	containerList, err := sdk.ComposeContainerList(listCtx, "")
	if err != nil {
		return err
	}
	projectMap := make(map[string][]container.Summary)
	for _, item := range containerList {
		name := item.Labels[define.ComposeLabelProject]
		projectMap[name] = append(projectMap[name], item)
	}
	for _, task := range taskList {
		if err := ctx.Err(); err != nil {
			return err
		}
		if task.Setting == nil || !task.Setting.IsPlugin() {
			continue
		}
		if err := self.syncTunnel(sdk.Name, task, projectMap[task.Name]); err != nil {
			slog.Warn("register plugin tunnel", "env", sdk.Name, "plugin", task.Name, "error", err)
		}
	}
	return nil
}

func (self Plugin) JoinTunnel(envName string, task *entity.Compose, containerList []compose.TaskResultRunContainerResult) error {
	lock := storage.NewMutex(pluginTunnelLock + envName)
	lock.Lock()
	defer lock.Unlock()
	projectList := make([]container.Summary, 0, len(containerList))
	for _, item := range containerList {
		if item.Container.Labels[define.ComposeLabelProject] == task.Name {
			projectList = append(projectList, item.Container)
		}
	}
	return self.syncTunnel(envName, task, projectList)
}

func (self Plugin) syncTunnel(envName string, task *entity.Compose, containerList []container.Summary) error {
	store := task.Setting.Store
	if store.Type != define.StoreTypeDPanel || store.AppName != task.Name {
		return nil
	}
	serviceMap := make(map[string][]tunnel.Option)
	for _, entry := range store.Runtime.Entry {
		if entry.Service != "" {
			serviceMap[entry.Service] = []tunnel.Option{tunnel.WithDynamicDial()}
		}
	}
	// API 权限只认安装时保存的官方源授权。
	if store.Url == define.StoreSystemPluginZipURL {
		host := strings.Trim(facade.GetConfig().GetString("server.http.host"), "[]")
		switch host {
		case "", "0.0.0.0":
			host = "127.0.0.1"
		case "::":
			host = "::1"
		}
		apiAddress := "tcp://" + net.JoinHostPort(host, facade.GetConfig().GetString("server.http.port"))
		const socketPath = "unix://" + pluginRunDir + "/api.sock"
		socketMap := make(map[string]bool)
		for _, item := range store.Runtime.Cap {
			if item.Name != define.StoreAppCapSocket {
				continue
			}
			for _, name := range item.Service {
				socketMap[name] = true
			}
		}
		for name := range socketMap {
			serviceMap[name] = append(serviceMap[name], tunnel.WithListen(socketPath), tunnel.WithForward(socketPath, apiAddress))
		}
	}

	// 停止的容器也要注册，只有原容器被删除时才结束保活。
	containerMap := make(map[string][]string)
	for _, item := range containerList {
		service := item.Labels[define.ComposeLabelService]
		if _, ok := serviceMap[service]; !ok || strings.EqualFold(item.Labels["com.docker.compose.oneoff"], "true") {
			continue
		}
		containerMap[service] = append(containerMap[service], item.ID)
	}
	var registerErr error
	for service, idList := range containerMap {
		if len(idList) > 1 {
			registerErr = errors.Join(registerErr, fmt.Errorf("multiple containers for compose service %s/%s/%s", envName, task.Name, service))
			continue
		}
		containerID := idList[0]
		name := fmt.Sprintf(pluginTunnelName, envName, containerID)
		optionList := append(serviceMap[service], tunnel.WithName(name), tunnel.WithMultiDial())
		create := func(ctx context.Context, sdk *docker.Client) (notice.Session, error) {
			target := containerdriver.Target{Client: sdk.Client, ContainerID: containerID, ControlDir: pluginRunDir}
			d, err := target.NewDriver(ctx)
			if err != nil {
				return nil, err
			}
			return tunnel.New(d, optionList...)
		}
		check := func(ctx context.Context, sdk *docker.Client) (bool, error) {
			return containerdriver.Target{Client: sdk.Client, ContainerID: containerID}.Exists(ctx)
		}
		if err := notice.Monitor.Keep(envName, name, create, notice.KeepOption{Check: check}); err != nil {
			registerErr = errors.Join(registerErr, err)
		}
	}
	return registerErr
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
	entry, _, ok := function.PluckArrayItemWalk(store.Runtime.Entry, func(item accessor.StoreAppEntryItem) bool {
		return item.Name == entryName
	})
	if !ok || entry.Service == "" {
		return nil, gorm.ErrRecordNotFound
	}
	containerList, err := sdk.ComposeContainerList(ctx, task.Name)
	if err != nil {
		return nil, err
	}
	target := pluginTarget{client: sdk.Client, address: entry.Url}
	for _, item := range containerList {
		if item.Labels[define.ComposeLabelService] != entry.Service || item.State != container.StateRunning ||
			strings.EqualFold(item.Labels["com.docker.compose.oneoff"], "true") {
			continue
		}
		if target.tunnelName != "" {
			return nil, fmt.Errorf("multiple running containers for compose service %q", entry.Service)
		}
		target.tunnelName = fmt.Sprintf(pluginTunnelName, sdk.Name, item.ID)
	}
	if target.tunnelName == "" {
		return nil, fmt.Errorf("plugin service %q is not running", entry.Service)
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
	client     *dockerclient.Client
	tunnelName string
	address    string
}

type pluginTargetKey struct{}

func (self pluginTarget) rewrite(request *httputil.ProxyRequest) {
	out := request.Out.WithContext(context.WithValue(request.Out.Context(), pluginTargetKey{}, self))
	request.Out = out
	// Transport 按 URL.Host 复用隧道连接；插件收到的 Host 仍是实际的容器内地址。
	out.URL.Scheme = "http"
	out.URL.User = nil
	out.URL.Host = fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%p/%s/%s", self.client, self.tunnelName, self.address)))
	if host, ok := strings.CutPrefix(self.address, "tcp://"); ok {
		out.Host = host
	} else {
		out.Host = "localhost"
	}
	out.Header.Del("Authorization")
	out.Header.Del("X-DPanel-Authorization")
	out.Header.Del("AuthorizationFd")
	out.Header.Del("Cookie")
	out.Header.Del("Referer")
	if out.Header.Get("Origin") != "" {
		out.Header.Set("Origin", "http://"+out.Host)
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
		t, err := tunnel.Get(target.tunnelName)
		if err != nil {
			return nil, err
		}
		return t.Dial(ctx, target.address)
	},
}
