package notice

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/events"
	"github.com/donknap/dpanel/common/function"
	"github.com/donknap/dpanel/common/service/docker"
	"github.com/donknap/dpanel/common/service/docker/types"
	"github.com/donknap/dpanel/common/service/ssh"
	"github.com/donknap/dpanel/common/service/storage"
	"github.com/donknap/dpanel/common/service/tunnel"
	sshdriver "github.com/donknap/dpanel/common/service/tunnel/driver/ssh"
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
	keepAliveMap map[string]*keepAliveTask
	ctx          context.Context
	ctxCancel    context.CancelFunc
	createdAt    time.Time // 创建时间，用于同名环境更新后，把旧的踢掉
}

func (self *client) Close() {
	self.ctxCancel()
	self.Clear()
	clear(self.keepAliveMap)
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
		tunnelClient, err := ssh.NewClient(
			ssh.WithServerInfo(self.dockerEnv.Tunnel.SSH),
			ssh.WithConnectContext(ctx),
		)
		if err != nil {
			return function.Ptr(false), err
		}
		t, err := tunnel.New(sshdriver.New(tunnelClient), tunnel.WithDial("tcp://"+address))
		if err != nil {
			return function.Ptr(false), err
		}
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
		dockerEnv:    dockerEnv,
		keepAliveMap: make(map[string]*keepAliveTask),
		createdAt:    time.Now(),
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

type Session interface {
	Done() <-chan struct{}
	Err() error
	Close() error
}

type KeepOption struct {
	// 只有明确返回 false 且没有错误才注销，检查失败时仍保留任务。
	Check func(ctx context.Context, sdk *docker.Client) (bool, error)
}

// Keep 每次用当前连接创建会话，连接断开时只关闭会话，保留注册。
func (self *monitor) Keep(envName, name string, create func(context.Context, *docker.Client) (Session, error), optionList ...KeepOption) error {
	if create == nil {
		return errors.New("keep requires a session creator")
	}
	var option KeepOption
	if len(optionList) > 0 {
		option = optionList[0]
	}
	return self.JoinKeepAlive(envName, name, func(ctx context.Context, sdk *docker.Client) error {
		session, err := create(ctx, sdk)
		if err == nil {
			select {
			case <-ctx.Done():
				return errors.Join(ctx.Err(), session.Close())
			case <-session.Done():
				err = errors.Join(session.Err(), session.Close())
			}
			// 会话正常关闭也需要重建，不能让调度器把它当作一次性任务完成。
			if err == nil {
				err = errors.New("keep alive session closed")
			}
		}
		if ctx.Err() != nil || option.Check == nil {
			return err
		}
		ok, checkErr := option.Check(ctx, sdk)
		if checkErr != nil {
			return errors.Join(err, checkErr)
		}
		if !ok {
			return nil
		}
		return err
	})
}

// KeepAliveFunc 执行一次任务。正常返回即注销，返回错误则重试，连接取消时保留注册。
type KeepAliveFunc func(ctx context.Context, sdk *docker.Client) error

type keepAliveTask struct {
	run    KeepAliveFunc
	cancel context.CancelFunc
	done   chan struct{}
}

// JoinKeepAlive 注册到环境而非某次连接。回调只能借用当次提供的 SDK。
func (self *monitor) JoinKeepAlive(envName, name string, fn KeepAliveFunc) error {
	if name == "" || fn == nil {
		return errors.New("keep alive requires a name and callback")
	}
	self.mu.Lock()
	defer self.mu.Unlock()
	v, ok := self.clients.Load(envName)
	if !ok || v.(*client).ctx.Err() != nil {
		return fmt.Errorf("Docker environment %q is not monitored", envName)
	}
	c := v.(*client)
	task := &keepAliveTask{run: fn}
	if old := c.keepAliveMap[name]; old != nil {
		if old.cancel != nil {
			old.cancel()
		}
		task.done = old.done
	}
	c.keepAliveMap[name] = task
	if c.dockerClient != nil {
		self.startKeepAlive(c, name, task)
	}
	return nil
}

// 持锁切换执行实例，等待旧实例释放资源和执行回调都在锁外进行。
func (self *monitor) startKeepAlive(c *client, name string, task *keepAliveTask) {
	sdk := c.dockerClient
	ctx, cancel := context.WithCancel(sdk.Ctx)
	previous := task.done
	done := make(chan struct{})
	task.cancel, task.done = cancel, done
	go func() {
		defer close(done)
		defer cancel()
		if previous != nil {
			<-previous
		}
		var delay time.Duration
		for ctx.Err() == nil {
			err := task.run(ctx, sdk)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				self.mu.Lock()
				if c.dockerClient == sdk && c.keepAliveMap[name] == task {
					delete(c.keepAliveMap, name)
				}
				self.mu.Unlock()
				return
			}
			slog.Warn("keep alive task failed", "env", sdk.Name, "name", name, "error", err)
			delay = min(max(time.Second, 2*delay), 30*time.Second)
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
		}
	}()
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
		for name, task := range c.keepAliveMap {
			self.startKeepAlive(c, name, task)
		}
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
