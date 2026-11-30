package ws

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	"sync"
	"time"

	"github.com/donknap/dpanel/app/common/logic"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

var (
	collect = NewCollection()
)

func NewClient(ctx *gin.Context, options ...Option) (*Client, error) {
	fd := fmt.Sprintf("fd:%s", ctx.Request.Header.Get("Sec-WebSocket-Key"))
	// ws 主动关掉管道
	options = append(options, WithMessageRecvHandler(MessageTypeProgressClose, func(message *RecvMessage) {
		closeMessage := struct {
			Type string `json:"type"`
			Data string `json:"data"`
		}{}
		slog.Info("ws event", "event", MessageTypeProgressClose, "fd", fd, "message", string(message.Message))
		if err := json.Unmarshal(message.Message, &closeMessage); err == nil {
			collect.progressMu.Lock()
			defer collect.progressMu.Unlock()
			collect.progressPip.Range(func(_, value any) bool {
				if v, ok := value.(*ProgressPip); ok && v.namespace.MessageType == closeMessage.Data {
					v.closeFd(fd, "client requested progress:close")
				}
				return true
			})
		}
	}))
	ws := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			return true
		},
		Error: func(w http.ResponseWriter, r *http.Request, status int, reason error) {},
	}
	wsConn, err := ws.Upgrade(ctx.Writer, ctx.Request, nil)
	if err != nil {
		return nil, err
	}
	ctxWs, ctxWsCancel := context.WithCancel(context.Background())
	client := &Client{
		Fd:            fd,
		Conn:          wsConn,
		CtxContext:    ctxWs,
		CtxCancelFunc: ctxWsCancel,
	}
	for _, option := range options {
		err = option(client)
		if err != nil {
			_ = client.Close()
			return nil, err
		}
	}
	if v, ok := ctx.Get("userInfo"); ok {
		client.UserId = v.(logic.UserInfo).UserId
	}
	collect.Join(client)
	slog.Info("ws connect", "fd", client.Fd, "goroutine", runtime.NumGoroutine(), "client total", collect.Total(), "progress total", collect.ProgressTotal())
	return client, nil
}

type Client struct {
	UserId             int32
	Fd                 string          // 业务系统中用户唯一标识
	Conn               *websocket.Conn // 当前 ws 连接
	CtxCancelFunc      context.CancelFunc
	CtxContext         context.Context
	writeLock          sync.Mutex
	closeOnce          sync.Once
	closeErr           error
	recvMessageHandler map[string]RecvMessageHandlerFn
	onClose            func()
}

func (self *Client) ReadMessage() {
	for {
		select {
		case <-self.CtxContext.Done():
			return
		default:
			recvMsgType, recvMsg, err := self.Conn.ReadMessage()
			if err != nil {
				slog.Info("stop read message goroutine", "fd", self.Fd)
				err = self.Close()
				if err != nil {
					slog.Warn("websocket", "client close", err)
				}
				return
			}
			recv := &RecvMessage{
				Fd:      self.Fd,
				Type:    recvMsgType,
				Message: recvMsg,
				RecvAt:  time.Now().Unix(),
			}
			if recv.IsPing() {
				BroadcastMessage <- NewRespMessage("", MessageTypeEvent, "pong")
				continue
			}
			content := recvMessageContent{}
			err = json.Unmarshal(recv.Message, &content)
			if err != nil {
				slog.Error("websocket", "unmarshal content", err)
			}
			if handler, ok := self.recvMessageHandler[content.Type]; ok {
				handler(recv)
			}
		}
	}
}

func (self *Client) SendMessage(message *RespMessage) error {
	if message.Data == nil {
		return nil
	}
	self.writeLock.Lock()
	defer self.writeLock.Unlock()
	err := self.Conn.WriteMessage(websocket.TextMessage, message.ToJson())
	if err != nil {
		return err
	}
	return nil
}

func (self *Client) Close() error {
	self.closeOnce.Do(func() {
		self.CtxCancelFunc()
		collect.Leave(self)
		if self.onClose != nil {
			self.onClose()
		}
		if self.Conn != nil {
			self.closeErr = self.Conn.Close()
		}
	})
	return self.closeErr
}
