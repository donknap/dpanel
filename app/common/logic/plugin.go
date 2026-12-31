package logic

import (
	"context"
	"crypto/rand"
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
	"golang.org/x/mod/semver"
	"gorm.io/datatypes"
	"gorm.io/gen"
	"gorm.io/gorm"
)

type Plugin struct{}

func (self Plugin) CheckPanelVersion(panelMinVersion string) error {
	if panelMinVersion == "" {
		return nil
	}
	minimum := "v" + strings.TrimPrefix(panelMinVersion, "v")
	if !semver.IsValid(minimum) {
		return function.ErrorMessage(define.ErrorMessageCommonFileParseFailed,
			"name", "manifest.yaml", "error", "invalid plugin.panelMinVersion: "+panelMinVersion)
	}
	panelVersion, _ := (Setting{}).getDPanelVersion()
	if panelVersion == "beta" {
		return nil
	}
	current := "v" + strings.TrimPrefix(panelVersion, "v")
	if !semver.IsValid(current) {
		return fmt.Errorf("invalid DPanel version: %q", panelVersion)
	}
	if semver.Compare(current, minimum) < 0 {
		return function.ErrorMessage(define.ErrorMessagePluginPanelVersionTooLow,
			"panelVersion", panelVersion, "panelMinVersion", panelMinVersion)
	}
	return nil
}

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
		datatypes.JSONQuery("setting").HasKey("store", "runtime"),
		datatypes.JSONQuery("setting").Equals(sdk.DockerEnv.GetComposeEnvName(), "dockerEnvName"),
	)...).Find()
	if err != nil {
		return fmt.Errorf("load plugin tunnel configuration: %w", err)
	}
	taskServiceMap := make(map[string]map[string]pluginTunnelService)
	for _, task := range taskList {
		if serviceMap := self.tunnelServiceMap(task); len(serviceMap) > 0 {
			taskServiceMap[task.Name] = serviceMap
		}
	}
	if len(taskServiceMap) == 0 {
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
	for taskName, serviceMap := range taskServiceMap {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := self.syncTunnel(sdk.Name, taskName, serviceMap, projectMap[taskName]); err != nil {
			slog.Warn("register compose tunnel", "env", sdk.Name, "task", taskName, "error", err)
		}
	}
	return nil
}

func (self Plugin) JoinTunnel(envName string, task *entity.Compose, containerList []compose.TaskResultRunContainerResult) error {
	serviceMap := self.tunnelServiceMap(task)
	if len(serviceMap) == 0 {
		return nil
	}
	projectList := make([]container.Summary, 0, len(containerList))
	for _, item := range containerList {
		if item.Container.Labels[define.ComposeLabelProject] == task.Name {
			projectList = append(projectList, item.Container)
		}
	}
	lock := storage.NewMutex(pluginTunnelLock + envName)
	lock.Lock()
	err := self.syncTunnel(envName, task.Name, serviceMap, projectList)
	lock.Unlock()
	if err != nil {
		return err
	}

	// 注册后由后台建立隧道，避免部署完成后首次刷新把启动中的隧道判为异常。
	checkErr := self.CheckTunnel(envName, task, containerList)
	if checkErr == nil {
		return nil
	}
	err = function.Wait(context.Background(), task, func(task *entity.Compose) bool {
		checkErr = self.CheckTunnel(envName, task, containerList)
		return checkErr == nil
	}, &function.WaitOption{Timeout: define.DockerConnectServerTimeout})
	if err != nil {
		return fmt.Errorf("wait for compose tunnel: %w", errors.Join(err, checkErr))
	}
	return nil
}

type pluginTunnelService struct {
	dynamicDial bool
	apiSocket   bool
}

// 自定义商店也能提供页面入口，但不能据此在容器内建立隧道或代理页面。
func (self Plugin) taskStore(task *entity.Compose) *accessor.ComposeStoreOption {
	if task.Setting == nil || !task.Setting.IsPlugin() {
		return nil
	}
	store := task.Setting.Store
	if store.Type != define.StoreTypeDPanel || store.AppName != task.Name {
		return nil
	}
	return store
}

func (self Plugin) tunnelServiceMap(task *entity.Compose) map[string]pluginTunnelService {
	store := self.taskStore(task)
	if store == nil {
		return nil
	}
	serviceMap := make(map[string]pluginTunnelService)
	for _, entry := range store.Runtime.Entry {
		if entry.Service != "" {
			serviceMap[entry.Service] = pluginTunnelService{dynamicDial: true}
		}
	}
	// API 权限只认安装时保存的官方源授权。
	if store.Url == define.StoreSystemPluginZipURL {
		for _, item := range store.Runtime.Cap {
			if item.Name != define.StoreAppCapSocket {
				continue
			}
			for _, name := range item.Service {
				service := serviceMap[name]
				service.apiSocket = true
				serviceMap[name] = service
			}
		}
	}
	return serviceMap
}

func (self Plugin) CheckTunnel(envName string, task *entity.Compose, containerList []compose.TaskResultRunContainerResult) error {
	serviceMap := self.tunnelServiceMap(task)
	if len(serviceMap) == 0 {
		return nil
	}
	for _, item := range containerList {
		if item.Container.State != container.StateRunning || item.Container.Labels[define.ComposeLabelProject] != task.Name ||
			strings.EqualFold(item.Container.Labels["com.docker.compose.oneoff"], "true") {
			continue
		}
		if _, ok := serviceMap[item.Service]; !ok {
			continue
		}
		if _, err := tunnel.Get(fmt.Sprintf(pluginTunnelName, envName, item.Container.ID)); err != nil {
			return fmt.Errorf("plugin service %s: %w", item.Service, err)
		}
	}
	return nil
}

func (self Plugin) syncTunnel(envName, taskName string, serviceMap map[string]pluginTunnelService, containerList []container.Summary) error {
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
			registerErr = errors.Join(registerErr, fmt.Errorf("multiple containers for compose service %s/%s/%s", envName, taskName, service))
			continue
		}
		containerID := idList[0]
		name := fmt.Sprintf(pluginTunnelName, envName, containerID)
		optionList := []tunnel.Option{tunnel.WithName(name), tunnel.WithMultiDial()}
		if serviceMap[service].dynamicDial {
			optionList = append(optionList, tunnel.WithDynamicDial())
		}
		if serviceMap[service].apiSocket {
			host := strings.Trim(facade.GetConfig().GetString("server.http.host"), "[]")
			switch host {
			case "", "0.0.0.0":
				host = "127.0.0.1"
			case "::":
				host = "::1"
			}
			apiAddress := "tcp://" + net.JoinHostPort(host, facade.GetConfig().GetString("server.http.port"))
			const socketPath = "unix://" + pluginRunDir + "/api.sock"
			optionList = append(optionList, tunnel.WithListen(socketPath), tunnel.WithForward(socketPath, apiAddress))
		}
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

const (
	pluginProxyTTL           = time.Hour
	pluginProxyKey           = "plugin:proxy:%p:%q:%q:%q:%q"
	pluginProxyTaskRevokeKey = "plugin:proxy:task:%d"
	pluginProxyUserRevokeKey = "plugin:proxy:user:%d"
)

type pluginProxyGrant struct {
	handler     http.Handler
	taskId      int32
	userId      int32
	autoLogin   bool
	loginTime   time.Time
	prepareTime time.Time
}

func (self Plugin) PrepareProxy(ctx context.Context, sdk *docker.Client, user UserInfo, pluginName, entryName string) (string, error) {
	if !function.IsSafeString(pluginName, function.StringRuleName) || !function.IsSafeString(entryName, function.StringRuleName) ||
		strings.ContainsAny(pluginName, "?#%;") || strings.ContainsAny(entryName, "?#%;") {
		return "", gorm.ErrRecordNotFound
	}
	grant := pluginProxyGrant{
		userId:      user.UserId,
		autoLogin:   user.AutoLogin,
		loginTime:   user.IssuedAt.Time,
		prepareTime: time.Now(),
	}
	task, err := dao.Compose.WithContext(ctx).Where(dao.Compose.Name.Eq(pluginName)).Where(gen.Cond(
		datatypes.JSONQuery("setting").Equals(sdk.DockerEnv.GetComposeEnvName(), "dockerEnvName"),
	)...).First()
	if err != nil {
		return "", err
	}
	store := self.taskStore(task)
	if task.Name != pluginName || store == nil {
		return "", gorm.ErrRecordNotFound
	}
	entry, _, ok := function.PluckArrayItemWalk(store.Runtime.Entry, func(item accessor.StoreAppEntryItem) bool {
		return item.Name == entryName
	})
	if !ok || entry.Service == "" {
		return "", gorm.ErrRecordNotFound
	}
	containerList, err := sdk.ComposeContainerList(ctx, task.Name)
	if err != nil {
		return "", err
	}
	target := pluginTarget{client: sdk.Client, address: entry.Url}
	for _, item := range containerList {
		if item.Labels[define.ComposeLabelService] != entry.Service || item.State != container.StateRunning ||
			strings.EqualFold(item.Labels["com.docker.compose.oneoff"], "true") {
			continue
		}
		if target.tunnelName != "" {
			return "", fmt.Errorf("multiple running containers for compose service %q", entry.Service)
		}
		target.tunnelName = fmt.Sprintf(pluginTunnelName, sdk.Name, item.ID)
	}
	if target.tunnelName == "" {
		return "", fmt.Errorf("plugin service %q is not running", entry.Service)
	}
	grant.taskId = task.ID
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !grant.valid() {
		return "", function.ErrorMessage(define.ErrorMessageUserNoPermission)
	}
	prefix := path.Join(function.RouterRootPlugin(), pluginName, entryName)
	grant.handler = http.StripPrefix(prefix, &httputil.ReverseProxy{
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
	})
	ttl := time.Until(grant.prepareTime.Add(pluginProxyTTL))
	if user.ExpiresAt != nil {
		ttl = min(ttl, time.Until(user.ExpiresAt.Time))
	}
	if ttl <= 0 {
		return "", function.ErrorMessage(define.ErrorMessageUserNoPermission)
	}
	token := rand.Text()
	key := fmt.Sprintf(pluginProxyKey, sdk.Client, sdk.Name, pluginName, entryName, token)
	storage.Cache.Set(key, grant, ttl)
	return token, nil
}

func (self Plugin) Proxy(sdk *docker.Client, token, pluginName, entryName string) http.Handler {
	key := fmt.Sprintf(pluginProxyKey, sdk.Client, sdk.Name, pluginName, entryName, token)
	grant, ok := storage.LoadCache[pluginProxyGrant](key)
	if !ok || sdk.Ctx.Err() != nil || !grant.valid() {
		return nil
	}
	return grant.handler
}

func (self pluginProxyGrant) valid() bool {
	if start, ok := storage.LoadCache[time.Time](storage.CacheKeyCommonServerStartTime); !ok || self.loginTime.Before(start) {
		return false
	}
	if !self.autoLogin {
		if _, ok := storage.LoadCache[UserInfo](fmt.Sprintf(storage.CacheKeyCommonUserInfo, self.userId)); !ok {
			return false
		}
	}
	// 按任务和用户撤销所有入口，不扫描缓存，也不让并发中的旧 Prepare 重新授予访问权。
	if revoke, ok := storage.LoadCache[time.Time](fmt.Sprintf(pluginProxyTaskRevokeKey, self.taskId)); ok && self.prepareTime.Before(revoke) {
		return false
	}
	if revoke, ok := storage.LoadCache[time.Time](fmt.Sprintf(pluginProxyUserRevokeKey, self.userId)); ok && self.prepareTime.Before(revoke) {
		return false
	}
	return true
}

func (self Plugin) RevokeTaskProxy(taskId int32) {
	storage.Cache.Set(fmt.Sprintf(pluginProxyTaskRevokeKey, taskId), time.Now(), pluginProxyTTL)
}

func (self Plugin) RevokeUserProxy(userId int32) {
	storage.Cache.Set(fmt.Sprintf(pluginProxyUserRevokeKey, userId), time.Now(), pluginProxyTTL)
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
