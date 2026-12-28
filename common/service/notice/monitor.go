package notice

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/events"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/docker/types"
	containerexec "github.com/donknap/dpanel/common/service/exec/container"
	"github.com/donknap/dpanel/common/service/ssh"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/service/tunnel"
	"github.com/donknap/dpanel/common/types/define"
	"github.com/donknap/dpanel/common/types/event"
	"github.com/patrickmn/go-cache"
	"github.com/we7coreteam/w7-rangine-go/v2/pkg/support/facade"
)

// 跳过这些重复的事件
var skipActionLog = []string{
	"exec_create",
	"exec_die",
}

// 只记录这些属性值
var keepAttribute = []string{
	"name", "image",
}

var Monitor = NewMonitor()

func NewMonitor() *monitor {
	o := &monitor{
		clients: sync.Map{},
	}
	o.ctx, o.ctxCancel = context.WithCancel(context.Background())
	return o
}

type client struct {
	dockerEnv    *types.DockerEnv
	dockerClient *docker.Client
	socketMap    map[string]*docker.Client
	ctx          context.Context
	ctxCancel    context.CancelFunc
	createdAt    time.Time // 创建时间，用于同名环境更新后，把旧的踢掉
}

func (self *client) Close() {
	self.ctxCancel()
	self.Clear()
	// 因为需要重复的使用监控 client，关掉旧的后，还需要再新建一个新的上下文
	//self.ctx, self.ctxCancel = context.WithCancel(context.Background())
}

func (self *client) Clear() {
	if self.dockerClient != nil {
		self.dockerClient.Close()
		self.dockerClient = nil
	}
}

func (self *client) checkConnection() (*bool, error) {
	var address string
	switch self.dockerEnv.RemoteType {
	case define.DockerRemoteTypeTcp:
		endpoint, err := url.Parse(self.dockerEnv.Address)
		if err != nil || endpoint.Scheme != "tcp" || endpoint.Host == "" {
			return nil, errors.New("invalid TCP Docker address")
		}
		address = endpoint.Host
	case define.DockerRemoteTypeSSH:
		info := self.dockerEnv.SshServerInfo
		if info == nil || info.Address == "" {
			return nil, errors.New("invalid SSH server address")
		}
		port := info.Port
		if port == 0 {
			port = 22
		}
		address = net.JoinHostPort(strings.Trim(info.Address, "[]"), strconv.Itoa(port))
	default:
		return nil, nil
	}

	ctx, cancel := context.WithTimeout(self.ctx, define.DockerConnectServerTimeout)
	defer cancel()
	dialContext := (&net.Dialer{}).DialContext
	if self.dockerEnv.Tunnel != nil {
		client, err := ssh.NewClient(
			ssh.WithServerInfo(self.dockerEnv.Tunnel.SSH),
			ssh.WithConnectContext(ctx),
		)
		if err != nil {
			return function.Ptr(false), err
		}
		t, err := tunnel.New(tunnel.WithSSH(client))
		if err != nil {
			return function.Ptr(false), err
		}
		defer t.Close()
		dialContext = t.DialContext
	}
	conn, err := dialContext(ctx, "tcp", address)
	if err != nil {
		return function.Ptr(false), err
	}
	_ = conn.Close()
	return function.Ptr(true), nil
}

type monitor struct {
	mu        sync.Mutex
	ctx       context.Context
	ctxCancel context.CancelFunc
	clients   sync.Map // 监控的实体对像 *client
}

func (self *monitor) Close() {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.ctxCancel()
	self.clients.Range(func(key, value interface{}) bool {
		if v, ok := value.(*client); ok {
			v.Close()
			storage.Cache.Delete(fmt.Sprintf(storage.CacheKeyDockerStatus, v.dockerEnv.Name))
		}
		return true
	})
}

// Join 在加入时，首先检查之前是否存在，如果存在也强制退出，适用于编辑更新配置时
func (self *monitor) Join(dockerEnv *types.DockerEnv) {
	self.mu.Lock()
	defer self.mu.Unlock()

	c := &client{
		dockerEnv: dockerEnv,
		socketMap: make(map[string]*docker.Client),
		createdAt: time.Now(),
	}
	c.ctx, c.ctxCancel = context.WithCancel(self.ctx)
	if v, ok := self.clients.Swap(dockerEnv.Name, c); ok {
		v.(*client).Close()
	}
	storage.Cache.Delete(fmt.Sprintf(storage.CacheKeyDockerStatus, dockerEnv.Name))

	go self.listen(c)
}

func (self *monitor) Leave(name string) {
	self.mu.Lock()
	defer self.mu.Unlock()
	if v, ok := self.clients.LoadAndDelete(name); ok {
		if c, ok := v.(*client); ok {
			c.Close()
		}
	}
	storage.Cache.Delete(fmt.Sprintf(storage.CacheKeyDockerStatus, name))
}

func (self *monitor) Clients() map[string]*docker.Client {
	self.mu.Lock()
	defer self.mu.Unlock()
	clients := make(map[string]*docker.Client)
	self.clients.Range(func(key, value interface{}) bool {
		if c, ok := value.(*client); ok && c.dockerClient != nil {
			clients[key.(string)] = c.dockerClient
		}
		return true
	})
	return clients
}

// JoinSocket 在当前 Docker 连接的生命周期内为每个容器维护一条通道。
func (self *monitor) JoinSocket(envName, containerID string) error {
	const apiSocketPath = "/run/dpanel/api.sock"
	self.mu.Lock()
	defer self.mu.Unlock()
	if containerID == "" {
		return errors.New("socket requires a container ID")
	}
	v, ok := self.clients.Load(envName)
	if !ok || v.(*client).dockerClient == nil {
		return errors.New("Docker monitor is not connected")
	}
	c := v.(*client)
	sdk := c.dockerClient
	if c.socketMap[containerID] == sdk {
		return nil
	}
	c.socketMap[containerID] = sdk
	go func() {
		defer func() {
			self.mu.Lock()
			defer self.mu.Unlock()
			// Docker 重连后，同一容器可能已经由新连接接管。
			if c.socketMap[containerID] == sdk {
				delete(c.socketMap, containerID)
			}
		}()

		log := slog.With("name", sdk.Name, "container", containerID)
		log.Debug("monitor socket start")
		var delay time.Duration
		var dirReady bool
		for sdk.Ctx.Err() == nil {
			var err error
			if !dirReady {
				ctx, cancel := context.WithTimeout(sdk.Ctx, define.DockerConnectServerTimeout)
				_, err = containerexec.QuickRun(ctx, sdk.Client, containerID, "mkdir", "-p", path.Dir(apiSocketPath))
				cancel()
				dirReady = err == nil
			}
			if err == nil {
				err = self.serveSocket(sdk, containerID, apiSocketPath)
			}
			if sdk.Ctx.Err() != nil {
				return
			}
			if err == net.ErrClosed {
				delay = 0
				continue
			}
			if err != nil {
				log.Warn("monitor socket failed", "error", err)
			}
			dirReady = false
			ctx, cancel := context.WithTimeout(sdk.Ctx, define.DockerConnectServerTimeout)
			_, err = sdk.Client.ContainerInspect(ctx, containerID)
			cancel()
			if errdefs.IsNotFound(err) {
				return
			}
			if err != nil && sdk.Ctx.Err() == nil {
				log.Warn("monitor socket inspect failed", "error", err)
			}
			delay = min(max(time.Second, 2*delay), 30*time.Second)
			select {
			case <-sdk.Ctx.Done():
				return
			case <-time.After(delay):
			}
		}
	}()
	return nil
}

func (self *monitor) serveSocket(sdk *docker.Client, containerID, socketPath string) error {
	t, err := tunnel.New(tunnel.WithContainer(sdk.Client, containerID))
	if err != nil {
		return err
	}
	listener, err := t.Listen(sdk.Ctx, "unix", socketPath)
	_ = t.Close()
	if err != nil {
		return err
	}
	defer listener.Close()
	stop := context.AfterFunc(sdk.Ctx, func() { _ = listener.Close() })
	defer stop()

	host := strings.Trim(facade.GetConfig().GetString("server.http.host"), "[]")
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	address := net.JoinHostPort(host, facade.GetConfig().GetString("server.http.port"))
	dialer := net.Dialer{Timeout: define.DockerConnectServerTimeout}
	for {
		// 单连接隧道在下一次 Accept 返回 Exec 的实际错误或 net.ErrClosed。
		pluginConn, err := listener.Accept()
		if err != nil {
			return err
		}
		// Accept 只表示 Exec 管道就绪，等插件发来数据再占用面板连接。
		reader := bufio.NewReader(pluginConn)
		if _, err = reader.Peek(1); err != nil {
			_ = pluginConn.Close()
			if errors.Is(err, io.ErrClosedPipe) || errors.Is(err, io.EOF) {
				continue
			}
			return err
		}
		panelConn, err := dialer.DialContext(sdk.Ctx, "tcp", address)
		if err != nil {
			_ = pluginConn.Close()
			return err
		}
		stopPanel := context.AfterFunc(sdk.Ctx, func() { _ = panelConn.Close() })
		done := make(chan error, 2)
		forward := func(dst io.Writer, src io.Reader) {
			_, err := io.Copy(dst, src)
			done <- err
		}
		go forward(panelConn, reader)
		go forward(pluginConn, panelConn)
		err = <-done
		stopPanel()
		_ = panelConn.Close()
		_ = pluginConn.Close()
		<-done
		if err != nil && !errors.Is(err, io.ErrClosedPipe) {
			return err
		}
	}
}

func (self *monitor) listen(c *client) {
	var initErr error
	status := types.DockerStatus{}
	cacheKey := fmt.Sprintf(storage.CacheKeyDockerStatus, c.dockerEnv.Name)

	for {
		if c.ctx.Err() != nil {
			return
		}
		// 同名环境更新后，旧监控不能覆盖新连接的状态。
		self.mu.Lock()
		if v, ok := self.clients.Load(c.dockerEnv.Name); !ok || v.(*client).createdAt.After(c.createdAt) {
			c.Close()
			self.mu.Unlock()
			return
		}
		if c.ctx.Err() != nil {
			self.mu.Unlock()
			return
		}
		if initErr != nil {
			status.Available = false
			status.Message = fmt.Sprintf("%s, at %s", initErr.Error(), time.Now().Format(define.DateShowYmdHis))
			storage.Cache.Set(cacheKey, status, cache.NoExpiration)
		}
		self.mu.Unlock()
		if initErr != nil {
			facade.GetEvent().Publish(event.DockerDaemonEvent, event.DockerDaemonPayload{
				DockerEnvName: c.dockerEnv.Name,
				Status:        status,
			})
			select {
			case <-time.After(10 * time.Second):

			case <-c.ctx.Done():
				slog.Debug("monitor closed by monitor", "name", c.dockerEnv.Name, "error", initErr)
				return
			case <-self.ctx.Done():
				slog.Debug("monitor closed", "error", initErr)
				return
			}
		}

		// 端口可达性按实际连接链路探测，Docker API 失败不等同于端口不可达。
		reachable, err := c.checkConnection()
		self.mu.Lock()
		if v, ok := self.clients.Load(c.dockerEnv.Name); !ok || v != c || c.ctx.Err() != nil {
			self.mu.Unlock()
			return
		}
		status.Reachable = reachable
		storage.Cache.Set(cacheKey, status, cache.NoExpiration)
		self.mu.Unlock()
		if err != nil {
			initErr = err
			continue
		}

		slog.Debug("monitor start", "name", c.dockerEnv.Name, "remoteType", c.dockerEnv.RemoteType, "tlsEnabled", c.dockerEnv.EnableTLS, "previousAttemptFailed", initErr != nil)

		var sdk *docker.Client
		if sdk, initErr = docker.NewClientWithDockerEnv(c.dockerEnv); initErr != nil {
			continue
		}

		pingCtx, pingCancel := context.WithTimeout(c.ctx, define.DockerConnectServerTimeout)
		_, initErr = sdk.Client.Ping(pingCtx)
		pingCancel()
		if initErr != nil {
			sdk.Close()
			if c.ctx.Err() != nil {
				return
			}
			continue
		}
		self.mu.Lock()
		if v, ok := self.clients.Load(c.dockerEnv.Name); !ok || v != c || c.ctx.Err() != nil {
			self.mu.Unlock()
			sdk.Close()
			return
		}
		c.dockerClient = sdk
		status.Available = true
		status.Message = ""
		storage.Cache.Set(cacheKey, status, cache.NoExpiration)
		self.mu.Unlock()

		slog.Debug("monitor publish event", "name", c.dockerEnv.Name)
		facade.GetEvent().Publish(event.DockerDaemonEvent, event.DockerDaemonPayload{
			DockerEnvName: c.dockerEnv.Name,
			Status:        status,
		})

		eventCtx, eventCancel := context.WithCancel(c.ctx)
		eventChan, errChan := sdk.Client.Events(eventCtx, events.ListOptions{})
		checkTicker := time.NewTicker(10 * time.Second)

	eventLoop:
		for {
			select {
			case <-c.ctx.Done():
				slog.Debug("monitor closed by monitor", "name", c.dockerEnv.Name)
				break eventLoop
			case <-self.ctx.Done():
				slog.Debug("monitor closed")
				break eventLoop
			case <-checkTicker.C:
				// 跳板仍在线时，事件流可能迟迟不报错，必须检查目标 Docker 的响应。
				pingCtx, pingCancel := context.WithTimeout(c.ctx, define.DockerConnectServerTimeout)
				_, initErr = sdk.Client.Ping(pingCtx)
				pingCancel()
				if initErr != nil {
					break eventLoop
				}
			case message, ok := <-eventChan:
				if !ok {
					initErr = fmt.Errorf("docker event stream closed")
					break eventLoop
				}
				if facade.GetConfig().GetString("app.env") == "debug" {
					if _, _, ok := function.PluckArrayItemWalk(skipActionLog, func(item string) bool {
						return strings.HasPrefix(string(message.Action), item)
					}); !ok {
						logMessage := message
						logMessage.Actor.Attributes = function.PluckMapWithKeys(message.Actor.Attributes, keepAttribute)
						slog.Debug("monitor message", "name", c.dockerEnv.Name, "message", logMessage)
					}
				}
				self.processor(c.dockerEnv.Name, message)
			case err, ok := <-errChan:
				if c.ctx.Err() != nil || self.ctx.Err() != nil {
					break eventLoop
				}
				if !ok || err == nil {
					initErr = fmt.Errorf("docker event stream closed")
				} else {
					initErr = fmt.Errorf("docker event stream failed: %w", err)
				}
				slog.Warn("monitor event stream failed", "name", c.dockerEnv.Name, "error", initErr)
				break eventLoop
			}
		}

		checkTicker.Stop()
		eventCancel()
		self.mu.Lock()
		c.Clear()
		self.mu.Unlock()
	}
}

func (self *monitor) processor(name string, message events.Message) {
	facade.GetEvent().Publish(event.DockerMessageEvent, event.DockerMessagePayload{
		DockerEnvName: name,
		Message:       message,
	})
}
