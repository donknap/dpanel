package tunnel

import (
	"errors"
	"net"
	"sync"

	"github.com/donknap/dpanel/common/service/tunnel/driver"
)

// 已建立的连接和等待确认的通道共用队列，何时确认由驱动决定。
type incoming struct {
	accept func() (driver.Conn, error)
	reject func()
}

type listener struct {
	addr    endpoint
	remote  driver.Listener
	queue   chan incoming
	mu      sync.Mutex
	manual  bool
	forward bool
	err     error
}

func (self *session) Listen(address string) (net.Listener, error) {
	target, err := parseEndpoint(address)
	if err != nil {
		return nil, err
	}
	l, err := self.claimListener(target, false)
	if err != nil {
		return nil, err
	}
	return l, nil
}

func (self *session) BindListener(target net.Addr, remote driver.Listener) {
	addr := endpoint{target.Network(), target.String()}
	l := &listener{addr: addr, remote: remote, queue: make(chan incoming, 32)}
	self.listenerMap[addr] = l
	if remote != nil {
		// x/crypto 的转发队列由所有监听共享，不能等到调用方 Accept 才消费。
		go l.receive()
	}
}

func (self *session) Offer(target net.Addr, accept func() (driver.Conn, error), reject func()) {
	l := self.listenerMap[endpoint{target.Network(), target.String()}]
	if l == nil {
		reject()
		return
	}
	l.enqueue(incoming{accept: accept, reject: reject})
}

func (self *listener) receive() {
	for {
		conn, err := self.remote.Accept()
		if err != nil {
			self.finish(err)
			return
		}
		self.enqueue(incoming{
			accept: func() (driver.Conn, error) { return conn, nil },
			reject: func() { _ = conn.Close() },
		})
	}
}

func (self *listener) enqueue(item incoming) {
	// 一个监听的队列满了不能阻塞同一 SSH 会话上的其他转发。
	self.mu.Lock()
	if self.err == nil {
		select {
		case self.queue <- item:
			self.mu.Unlock()
			return
		default:
		}
	}
	self.mu.Unlock()
	item.reject()
}

func (self *listener) Accept() (net.Conn, error) {
	for item := range self.queue {
		self.mu.Lock()
		err := self.err
		self.mu.Unlock()
		if err != nil {
			item.reject()
			return nil, err
		}
		conn, err := item.accept()
		if err != nil {
			continue
		}
		return conn, nil
	}
	return nil, self.err
}

func (self *listener) Addr() net.Addr { return self.addr }

func (self *listener) Close() error {
	if self.finish(net.ErrClosed) && self.remote != nil {
		return self.remote.Close()
	}
	return nil
}

func (self *listener) finish(err error) bool {
	self.mu.Lock()
	if self.err != nil {
		self.mu.Unlock()
		return false
	}
	self.err = err
	close(self.queue)
	self.mu.Unlock()
	for item := range self.queue {
		item.reject()
	}
	return true
}

// 手动 Accept 和自动转发不能争抢同一监听器。
func (self *session) claimListener(target endpoint, forward bool) (*listener, error) {
	if err := self.Err(); err != nil {
		return nil, err
	}
	l := self.listenerMap[target]
	if l == nil {
		return nil, errors.New("tunnel listener is not registered")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return nil, l.err
	}
	if l.forward || forward && l.manual {
		return nil, errors.New("tunnel listener is already in use")
	}
	l.forward = forward
	l.manual = !forward
	return l, nil
}
