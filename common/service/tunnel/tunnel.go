package tunnel

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/donknap/dpanel/common/service/tunnel/driver"
	"github.com/google/uuid"
)

type Handler interface {
	Name() string
	Check() error
	Dial(ctx context.Context, address string) (net.Conn, error)
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
	Listen(address string) (net.Listener, error)
	Done() <-chan struct{}
	Err() error
	Close() error
}

var sessionMap sync.Map // name -> *session

// Get 借用已就绪的隧道。使用方只关闭自己创建的连接。
func Get(name string) (Handler, error) {
	value, ok := sessionMap.Load(name)
	if !ok {
		return nil, errors.New("tunnel not found")
	}
	s := value.(*session)
	if err := s.Check(); err != nil {
		return nil, err
	}
	return s, nil
}

// New 先占用名称再启动驱动，避免同名会话同时绑定对端的 Socket。
func New(d driver.Driver, optionList ...Option) (_ Handler, err error) {
	if d == nil {
		return nil, errors.New("tunnel driver is required")
	}
	s := &session{
		driver:      d,
		dialMap:     make(map[endpoint]bool),
		listenerMap: make(map[endpoint]*listener),
		localMap:    make(map[endpoint]net.Listener),
	}
	s.ctx, s.cancel = context.WithCancelCause(context.Background())
	s.close = sync.OnceValue(s.shutdown)
	defer func() {
		if err != nil {
			s.Finish(err)
		}
	}()
	var dialList, listenList []net.Addr
	var forwardList []*forwardOption
	listenMap := make(map[endpoint]bool)
	for _, option := range optionList {
		switch {
		case option.name != nil:
			s.name = *option.name
		case option.multiDial:
			s.multiDial = true
		case option.dynamicDial:
			s.dynamicDial = true
		case option.forward != nil:
			forwardList = append(forwardList, option.forward)
		default:
			address := option.dial
			if option.listen != "" {
				address = option.listen
			}
			target, err := parseEndpoint(address)
			if err != nil {
				return nil, err
			}
			if target.network == "npipe" {
				return nil, errors.New("named pipes are local endpoints only")
			}
			if option.listen != "" {
				if !listenMap[target] {
					listenMap[target] = true
					listenList = append(listenList, target)
				}
			} else if !s.dialMap[target] {
				s.dialMap[target] = true
				dialList = append(dialList, target)
			}
		}
	}
	if !s.multiDial && len(listenList) != 0 {
		return nil, errors.New("tunnel listen requires reuse")
	}
	if !s.dynamicDial && len(dialList)+len(listenList) == 0 {
		return nil, errors.New("tunnel requires a dial or listen address")
	}
	if s.name == "" {
		s.name = uuid.NewString()
	}
	if _, exists := sessionMap.LoadOrStore(s.name, s); exists {
		return nil, errors.New("tunnel name already in use")
	}
	if err := d.Open(s.ctx, dialList, listenList, s.dynamicDial, s); err != nil {
		return nil, err
	}
	for _, item := range forwardList {
		if err := s.forward(item.address, item.localAddress); err != nil {
			return nil, err
		}
	}
	if err := s.Err(); err != nil {
		return nil, err
	}
	s.ready.Store(true)
	return s, nil
}

type session struct {
	name        string
	ready       atomic.Bool
	driver      driver.Driver
	ctx         context.Context
	cancel      context.CancelCauseFunc
	close       func() error
	timeout     time.Duration
	dynamicDial bool
	multiDial   bool
	dialStart   atomic.Bool
	dialMap     map[endpoint]bool
	listenerMap map[endpoint]*listener
	mu          sync.Mutex
	localMap    map[endpoint]net.Listener
}

func (self *session) Name() string          { return self.name }
func (self *session) Done() <-chan struct{} { return self.ctx.Done() }
func (self *session) Err() error            { return context.Cause(self.ctx) }

// Check 只检查会话状态，不向转发目标发起连接。
func (self *session) Check() error {
	if !self.ready.Load() {
		return errors.New("tunnel is starting")
	}
	return self.Err()
}

func (self *session) Start(timeout time.Duration) { self.timeout = timeout }

func (self *session) Finish(err error) {
	if err == nil {
		err = net.ErrClosed
	}
	self.cancel(err)
	_ = self.close()
}

func (self *session) shutdown() error {
	err := self.driver.Close()
	self.mu.Lock()
	for _, l := range self.localMap {
		_ = l.Close()
	}
	clear(self.localMap)
	self.mu.Unlock()
	for _, l := range self.listenerMap {
		l.finish(self.Err())
	}
	sessionMap.CompareAndDelete(self.name, self)
	return err
}

func (self *session) Close() error {
	self.cancel(net.ErrClosed)
	return self.close()
}
