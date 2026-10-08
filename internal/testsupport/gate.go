// Package testsupport supplies explicit integration fixtures without a framework.
package testsupport

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

// Gate faults only its own connections, so independent tests can run in parallel.
type Gate struct {
	listener    net.Listener
	upstream    string
	ctx         context.Context
	cancel      context.CancelFunc
	mu          sync.Mutex
	refused     bool
	delays      [2]time.Duration
	connections map[net.Conn]struct{}
	wg          sync.WaitGroup
}

func NewGate(ctx context.Context, upstream string) (*Gate, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(ctx)
	g := &Gate{
		listener:    l,
		upstream:    upstream,
		ctx:         ctx,
		cancel:      cancel,
		connections: make(map[net.Conn]struct{}),
	}
	g.wg.Add(1)
	go g.accept()

	return g, nil
}

func (g *Gate) Address() string {
	return g.listener.Addr().String()
}

func (g *Gate) Refuse(refuse bool) {
	g.mu.Lock()
	g.refused = refuse
	g.mu.Unlock()
}

func (g *Gate) Delay(toServer, toClient time.Duration) {
	g.mu.Lock()
	g.delays = [2]time.Duration{
		toServer,
		toClient,
	}
	g.mu.Unlock()
}

func (g *Gate) Disconnect() {
	g.mu.Lock()
	defer g.mu.Unlock()

	for c := range g.connections {
		c.Close()
	}
}

func (g *Gate) Close() {
	g.cancel()
	g.listener.Close()
	g.Disconnect()
	g.wg.Wait()
}

func (g *Gate) accept() {
	defer g.wg.Done()

	for {
		c, err := g.listener.Accept()
		if err != nil {
			return
		}

		g.mu.Lock()
		refused := g.refused
		if !refused {
			g.connections[c] = struct{}{}
		}

		g.mu.Unlock()

		if refused {
			c.Close()
			continue
		}

		g.wg.Add(1)
		go g.forward(c)
	}
}

func (g *Gate) forward(client net.Conn) {
	defer g.wg.Done()

	defer client.Close()

	defer func() {
		g.mu.Lock()
		delete(g.connections, client)
		g.mu.Unlock()
	}()

	upstream, err := (&net.Dialer{}).DialContext(
		g.ctx,
		"tcp",
		g.upstream,
	)
	if err != nil {
		return
	}

	defer upstream.Close()

	g.mu.Lock()
	g.connections[upstream] = struct{}{}
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.connections, upstream)
		g.mu.Unlock()
	}()

	done := make(chan struct{})
	go func() {
		defer close(done)

		g.copy(
			upstream,
			client,
			0,
		)
		upstream.Close()
		client.Close()
	}()
	g.copy(
		client,
		upstream,
		1,
	)
	upstream.Close()
	client.Close()
	<-done
}

func (g *Gate) copy(dst, src net.Conn, direction int) error {
	b := make([]byte, 32*1024)

	for {
		n, err := src.Read(b)
		if n > 0 {
			g.mu.Lock()
			delay := g.delays[direction]
			g.mu.Unlock()

			if delay > 0 {
				timer := time.NewTimer(delay)

				select {
				case <-timer.C:
				case <-g.ctx.Done():
					timer.Stop()
					return g.ctx.Err()
				}
			}

			if _, e := dst.Write(b[:n]); e != nil {
				return e
			}
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}

			return err
		}
	}
}
