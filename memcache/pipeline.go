package memcache

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
)

// Each connection allows one concurrent writer and one concurrent reader.
// Connections are created lazily, up to the configured pool capacity.
//
//   +-------------------+
//   |  Connection pool  |<----------------------+
//   +-------------------+                       |
//             |                                 |
//             | acquire                         | release
//             v                                 |
//   +-------------------+                       |
//   |    withWriter     |                       |
//   |  write request    |                       |
//   | enqueue pending   |-----------------------+
//   +-------------------+
//             |
//             | return pending
//             v
//   +---------+     +---------+     +---------+
//   |   P0    |---->|   P1    |---->|   P2    |
//   +---------+     +---------+     +---------+
//     reading         waiting         waiting

type backend struct {
	addr  net.Addr
	queue chan *pipeConn
}

func newBackend(addr net.Addr, connectionCount int) *backend {
	b := &backend{
		addr:  addr,
		queue: make(chan *pipeConn, connectionCount),
	}

	// Should we even create the connection right away?
	for range connectionCount {
		b.queue <- nil
	}

	return b
}

func (b *backend) dial(ctx context.Context) (*pipeConn, error) {
	var dialer net.Dialer
	nc, err := dialer.DialContext(ctx, b.addr.Network(), b.addr.String())
	if err != nil {
		return nil, err
	}

	ready := make(chan error)
	close(ready)

	return &pipeConn{
		nc:   nc,
		bw:   bufio.NewWriter(nc),
		br:   bufio.NewReader(nc),
		tail: ready,
	}, nil
}

func (b *backend) acquire(ctx context.Context) (*pipeConn, error) {
	var c *pipeConn
	select {
	case c = <-b.queue:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	if c == nil || c.failed.Load() {
		newConn, err := b.dial(ctx)
		if err != nil {
			b.release(c)
			return nil, err
		}
		c = newConn
	}

	return c, nil
}

func (b *backend) release(conn *pipeConn) {
	b.queue <- conn
}

func (b *backend) withWriter(ctx context.Context, fn func(*bufio.Writer) error) (*pending, error) {
	conn, err := b.acquire(ctx)
	if err != nil {
		return nil, err
	}

	defer b.release(conn)
	if err := fn(conn.bw); err != nil {
		return nil, conn.fail(err)
	}

	if err := conn.bw.Flush(); err != nil {
		return nil, conn.fail(err)
	}

	p := &pending{
		conn:     conn,
		previous: conn.tail,
		done:     make(chan error, 1),
	}

	conn.tail = p.done
	return p, nil
}

type pipeConn struct {
	nc net.Conn
	bw *bufio.Writer
	br *bufio.Reader

	tail   chan error
	failed atomic.Bool
}

func (c *pipeConn) fail(err error) error {
	if !c.failed.Swap(true) {
		_ = c.nc.Close()
	}
	return err
}

type pending struct {
	conn     *pipeConn
	previous <-chan error
	done     chan error
}

func (p *pending) withReader(ctx context.Context, fn func(*bufio.Reader) error) error {
	if err := <-p.previous; err != nil {
		p.done <- err
		return err
	}

	var connErr error
	defer func() {
		p.done <- connErr
	}()

	err := fn(p.conn.br)
	if err != nil && !resumableError(err) {
		connErr = p.conn.fail(err)
	}

	return err
}

func getMulti(ctx context.Context, b *backend, keys []string) error {
	pending, err := b.withWriter(ctx, func(w *bufio.Writer) error {
		if _, err := fmt.Fprintf(w, "gets %s\r\n", strings.Join(keys, " ")); err != nil {
			return err
		}
		return nil
	})

	if err != nil {
		return err
	}

	return pending.withReader(ctx, func(r *bufio.Reader) error {
		_ = r
		return nil
	})
}
