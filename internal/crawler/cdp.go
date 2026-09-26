package crawler

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

type message struct {
	ID      int64          `json:"id,omitempty"`
	Session string         `json:"sessionId,omitempty"`
	Method  string         `json:"method,omitempty"`
	Params  jsontext.Value `json:"params,omitempty"`
	Result  jsontext.Value `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type cdpClient struct {
	conn    *websocket.Conn
	ctx     context.Context
	cancel  context.CancelFunc
	next    atomic.Int64
	mu      sync.Mutex
	pending map[int64]chan message
	events  chan message
	done    chan struct{}
	err     error
}

type session struct {
	client *cdpClient
	id     string
}

func dialCDP(
	ctx context.Context,
	socket, path string,
	maxBytes int64,
	handshake time.Duration,
) (*cdpClient, error) {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(
				ctx,
				"unix",
				socket,
			)
		},
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, handshake)
	defer dialCancel()
	conn, _, err := websocket.Dial(
		dialCtx,
		"ws://localhost"+path,
		&websocket.DialOptions{HTTPClient: &http.Client{Transport: transport}},
	)
	if err != nil {
		transport.CloseIdleConnections()

		return nil, err
	}

	conn.SetReadLimit(maxBytes)
	ctx, cancel := context.WithCancel(ctx)
	c := &cdpClient{
		conn:    conn,
		ctx:     ctx,
		cancel:  cancel,
		pending: make(map[int64]chan message),
		events:  make(chan message, 4096),
		done:    make(chan struct{}),
	}
	go c.read()

	return c, nil
}

func (c *cdpClient) Close() {
	c.cancel()
	c.conn.CloseNow()
	<-c.done
}

func (c *cdpClient) read() {
	defer close(c.done)
	defer c.cancel()

	for {
		_, b, err := c.conn.Read(c.ctx)
		if err != nil {
			c.mu.Lock()
			c.err = err
			c.mu.Unlock()

			return
		}

		var m message
		if err = json.Unmarshal(b, &m); err != nil {
			c.mu.Lock()
			c.err = err
			c.mu.Unlock()

			return
		}

		if m.ID != 0 {
			c.mu.Lock()
			ch := c.pending[m.ID]
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		} else {
			// Do not let a full event queue prevent delivery of command replies.
			select {
			case c.events <- m:
			default:
				c.mu.Lock()
				c.err = errors.New("CDP event queue exhausted")
				c.mu.Unlock()
				return
			}
		}
	}
}

func (s session) Execute(
	ctx context.Context,
	method string,
	params, result any,
) error {
	c := s.client
	id := c.next.Add(1)
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}

	request := message{
		ID:      id,
		Session: s.id,
		Method:  method,
		Params:  raw,
	}
	b, err := json.Marshal(request)
	if err != nil {
		return err
	}

	ch := make(chan message, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	if err = c.conn.Write(
		ctx,
		websocket.MessageText,
		b,
	); err != nil {
		return err
	}

	select {
	case <-ctx.Done():
		return fmt.Errorf(
			"%s: %w",
			method,
			ctx.Err(),
		)
	case <-c.done:
		c.mu.Lock()
		err := c.err
		c.mu.Unlock()
		return fmt.Errorf("CDP disconnected: %w", err)
	case m := <-ch:
		if m.Error != nil {
			return fmt.Errorf(
				"%s: %s",
				method,
				m.Error.Message,
			)
		}
		if result != nil {
			return json.Unmarshal(m.Result, result)
		}
		return nil
	}
}
