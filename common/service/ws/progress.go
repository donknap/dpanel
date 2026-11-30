package ws

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"github.com/donknap/dpanel/app/common/logic"
	"github.com/gin-gonic/gin"
)

type ProgressWrite func(p []byte) ([]byte, error)

func PushEvent(messageType string, data interface{}) {
	BroadcastMessage <- NewRespMessage("", messageType, data)
}

// NewProgressPip 按消息类型创建无 fd 的任务管道；同一类型的新管道会关闭旧管道。
func NewProgressPip(messageType string) *ProgressPip {
	collect.progressMu.Lock()
	defer collect.progressMu.Unlock()

	return newProgressPip(ProgressNamespace{MessageType: messageType})
}

// newProgressPip 创建并登记管道，调用方必须持有 collect.progressMu。
func newProgressPip(namespace ProgressNamespace) *ProgressPip {
	ctx, cancelFunc := context.WithCancel(context.Background())
	process := &ProgressPip{
		namespace:  namespace,
		progressMu: &collect.progressMu,
		ctx:        ctx,
		cancel:     cancelFunc,
	}
	if p, exists := collect.progressPip.LoadAndDelete(namespace); exists {
		if v, ok := p.(*ProgressPip); ok {
			v.close(errors.New("replaced by a new progress pipe"))
		}
	}
	collect.progressPip.Store(namespace, process)
	slog.Debug("progress status create", "name", namespace.Name())
	go func() {
		<-process.ctx.Done()
		collect.progressMu.Lock()
		defer collect.progressMu.Unlock()
		message := "task closed the progress pipe"
		if process.err != nil {
			message = process.err.Error()
		}
		slog.Debug("progress status close", "name", namespace.Name(), "message", message)
		collect.progressPip.CompareAndDelete(process.namespace, process)
	}()
	return process
}

type ProgressNamespace struct {
	UserID int32
	// Docker Client 按用户与 DockerEnv 关联后，DockerEnvName 再参与命名空间隔离。
	DockerEnvName string
	MessageType   string
}

func (self ProgressNamespace) Name() string {
	return fmt.Sprintf("%s:%d:%s", self.DockerEnvName, self.UserID, self.MessageType)
}

// NewFdProgressPip 在 owner 退出后由下一次请求重建共享管道。
// owner 仅在本次请求创建管道时为 true，调用方只能由 owner 启动生产任务。
func NewFdProgressPip(http *gin.Context, dockerEnvName, messageType string) (*ProgressPip, bool, error) {
	fd := ""
	namespace := ProgressNamespace{
		DockerEnvName: dockerEnvName,
		MessageType:   messageType,
	}
	if data, exists := http.Get("userInfo"); exists {
		userInfo := data.(logic.UserInfo)
		fd = userInfo.Fd
		namespace.UserID = userInfo.UserId
	} else {
		return nil, false, errors.New("fd not found")
	}
	if fd == "" {
		return nil, false, errors.New("fd not found")
	}

	collect.progressMu.Lock()
	defer collect.progressMu.Unlock()

	process := collect.GetProgressPip(namespace)
	owner := false
	if process == nil || process.ctx.Err() != nil || process.fd == nil || process.fd.owner == "" {
		subscription := &progressFd{owner: fd}
		if process != nil && process.fd != nil {
			subscription.memberList = slices.Clone(process.fd.memberList)
		}
		process = newProgressPip(namespace)
		process.fd = subscription
		owner = true
	}
	if !slices.Contains(process.fd.memberList, fd) {
		process.fd.memberList = append(process.fd.memberList, fd)
	}
	return process, owner, nil
}

type progressFd struct {
	owner      string
	memberList []string
}

type ProgressPip struct {
	namespace    ProgressNamespace
	progressMu   *sync.Mutex
	fd           *progressFd
	ctx          context.Context
	cancel       context.CancelFunc
	err          error
	OnWrite      func(p string) error
	OnWriteBytes func(p []byte) error
	IsKeepAlive  bool // 保持运行，除非前端终止或是 process:close，不受 ws 连接断开影响
}

func (self *ProgressPip) Write(p []byte) (n int, err error) {
	temp := string(p)
	if self.OnWrite != nil {
		err = self.OnWrite(temp)
		if err != nil {
			return 0, err
		}
	} else {
		self.BroadcastMessage(temp)
	}
	return len(p), nil
}

func (self *ProgressPip) BroadcastMessage(data interface{}) {
	if self.fd == nil {
		BroadcastMessage <- NewRespMessage("", self.namespace.MessageType, data)
		return
	}
	for _, fd := range self.fdList() {
		BroadcastMessage <- NewRespMessage(fd, self.namespace.MessageType, data)
	}
}

// Close 直接关闭整条管道，不受 fd 数量影响。
func (self *ProgressPip) Close() {
	self.CloseWithError(nil)
}

func (self *ProgressPip) CloseWithError(err error) {
	self.progressMu.Lock()
	defer self.progressMu.Unlock()

	self.close(err)
}

// Wait 等待管道结束；请求取消时停止等待。
func (self *ProgressPip) Wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-self.ctx.Done():
		return nil
	}
}

// close 关闭管道，调用方必须持有 progressMu。
func (self *ProgressPip) close(err error) {
	if self.ctx.Err() != nil {
		return
	}
	self.err = err
	self.cancel()
}

// CloseFd 用于前端关闭消息和 WebSocket 断开：无 fd 管道直接关闭；
// 有 fd 的共用管道移除当前 fd，仅在最后一个 fd 退出时关闭。
func (self *ProgressPip) CloseFd(fd string) {
	self.progressMu.Lock()
	defer self.progressMu.Unlock()

	self.closeFd(fd, "subscription closed")
}

func (self *ProgressPip) closeFd(fd, message string) {
	if self.fd != nil {
		if self.fd.owner == fd {
			self.fd.owner = ""
		}
		if index := slices.Index(self.fd.memberList, fd); index >= 0 {
			self.fd.memberList = slices.Delete(self.fd.memberList, index, index+1)
		}
		if len(self.fd.memberList) != 0 {
			return
		}
	}
	self.close(errors.New(message))
}

func (self *ProgressPip) fdList() []string {
	self.progressMu.Lock()
	defer self.progressMu.Unlock()
	if self.fd == nil {
		return nil
	}
	return slices.Clone(self.fd.memberList)
}

func (self *ProgressPip) Done() <-chan struct{} {
	return self.ctx.Done()
}

func (self *ProgressPip) Context() context.Context {
	return self.ctx
}

func (self *ProgressPip) KeepAlive() *ProgressPip {
	self.progressMu.Lock()
	defer self.progressMu.Unlock()
	self.IsKeepAlive = true
	return self
}

func (self *ProgressPip) String() string {
	return fmt.Sprintf("messageType: %s, fd: %s", self.namespace.MessageType, strings.Join(self.fdList(), ","))
}
