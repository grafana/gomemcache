package memcache

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newTestBackend(t *testing.T, capacity int) (context.Context, *backend, *net.TCPListener) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	t.Cleanup(cancel)

	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	require.NoError(t, ln.SetDeadline(deadline))

	b := newBackend(ln.Addr(), capacity)
	t.Cleanup(func() {
		for len(b.queue) > 0 {
			if c := <-b.queue; c != nil {
				c.nc.Close()
			}
		}
	})
	return ctx, b, ln
}

func newTestPipeline(t *testing.T) (context.Context, *backend, *net.TCPConn) {
	t.Helper()
	ctx, b, ln := newTestBackend(t, 1)
	deadline, _ := ctx.Deadline()
	c, err := b.acquire(ctx)
	require.NoError(t, err)
	b.release(c)
	require.NoError(t, c.nc.SetDeadline(deadline))
	peer, err := ln.AcceptTCP()
	require.NoError(t, err)
	t.Cleanup(func() { peer.Close() })
	require.NoError(t, peer.SetDeadline(deadline))
	return ctx, b, peer
}

func writeTestRequest(w *bufio.Writer) error {
	_, err := w.WriteString("version\r\n")
	return err
}

func submitTestRequest(t *testing.T, ctx context.Context, b *backend) *pending {
	t.Helper()
	p, err := b.withWriter(ctx, writeTestRequest)
	require.NoError(t, err)
	return p
}

func readTestResponse(r *bufio.Reader) error {
	line, err := r.ReadSlice('\n')
	if err != nil {
		return err
	}
	return serverErrorFromLine(line)
}

func unexpectedRead(*bufio.Reader) error {
	return errors.New("reader called after fatal error")
}

func TestPipelineLazyDial(t *testing.T) {
	ctx, b, _ := newTestBackend(t, 2)
	require.Len(t, b.queue, 2)
	for range 2 {
		c := <-b.queue
		require.Nil(t, c)
		b.release(c)
	}

	first, err := b.acquire(ctx)
	require.NoError(t, err)
	defer b.release(first)
	require.NotNil(t, first)
	require.Len(t, b.queue, 1)
	unused := <-b.queue
	require.Nil(t, unused)
	b.release(unused)
}

func TestPipelineConnectionLimit(t *testing.T) {
	ctx, b, _ := newTestBackend(t, 2)
	first, err := b.acquire(ctx)
	require.NoError(t, err)
	second, err := b.acquire(ctx)
	require.NoError(t, err)
	defer b.release(second)
	require.NotSame(t, first, second)
	require.Empty(t, b.queue)

	// With both slots held, another caller can only wait or cancel.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = b.acquire(canceled)
	require.ErrorIs(t, err, context.Canceled)

	b.release(first)
	reused, err := b.acquire(ctx)
	require.NoError(t, err)
	defer b.release(reused)
	require.Same(t, first, reused)
}

func TestPipelineFailedInitialDialPreservesSlot(t *testing.T) {
	ctx, b, ln := newTestBackend(t, 1)
	b.addr = &net.TCPAddr{Port: -1}
	_, err := b.acquire(ctx)
	require.Error(t, err)
	require.Len(t, b.queue, 1)

	b.addr = ln.Addr()
	submitTestRequest(t, ctx, b)
}

func TestPipelineReadersRunInSubmissionOrder(t *testing.T) {
	ctx, b, peer := newTestPipeline(t)
	first := submitTestRequest(t, ctx, b)
	second := submitTestRequest(t, ctx, b)
	third := submitTestRequest(t, ctx, b)

	want := "version\r\nversion\r\nversion\r\n"
	got := make([]byte, len(want))
	_, err := io.ReadFull(peer, got)
	require.NoError(t, err)
	require.Equal(t, want, string(got))
	_, err = io.WriteString(peer, "one\r\ntwo\r\nthree\r\n")
	require.NoError(t, err)

	// Launch readers in reverse order. Each must see its own response.
	results := make(chan error, 3)
	read := func(p *pending, want string) {
		results <- p.withReader(ctx, func(r *bufio.Reader) error {
			line, err := r.ReadString('\n')
			if err == nil && line != want {
				t.Errorf("got %q, want %q", line, want)
			}
			return err
		})
	}
	go read(third, "three\r\n")
	go read(second, "two\r\n")
	go read(first, "one\r\n")
	for range 3 {
		select {
		case err := <-results:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for readers")
		}
	}
}

func TestPipelineResumableErrorStaysWithCaller(t *testing.T) {
	ctx, b, peer := newTestPipeline(t)
	first := submitTestRequest(t, ctx, b)
	second := submitTestRequest(t, ctx, b)
	_, err := io.WriteString(peer, "SERVER_ERROR busy\r\nVERSION 1\r\n")
	require.NoError(t, err)
	require.ErrorIs(t, first.withReader(ctx, readTestResponse), ErrServerError)
	require.False(t, first.conn.failed.Load())
	require.NoError(t, second.withReader(ctx, readTestResponse))
}

func TestPipelineReadFailureSurvivesReplacement(t *testing.T) {
	ctx, b, peer := newTestPipeline(t)
	first := submitTestRequest(t, ctx, b)
	second := submitTestRequest(t, ctx, b)
	last := submitTestRequest(t, ctx, b)
	require.NoError(t, peer.CloseWrite())
	readErr := first.withReader(ctx, readTestResponse)
	require.ErrorIs(t, readErr, io.EOF)
	require.True(t, first.conn.failed.Load())

	// A new writer can proceed before the old reader chain finishes.
	fresh := submitTestRequest(t, ctx, b)
	require.NotSame(t, first.conn, fresh.conn)
	require.ErrorIs(t, second.withReader(ctx, unexpectedRead), readErr)
	require.ErrorIs(t, last.withReader(ctx, unexpectedRead), readErr)
	require.False(t, fresh.conn.failed.Load())
}

func TestPipelineReadTimeoutFailsChain(t *testing.T) {
	ctx, b, _ := newTestPipeline(t)
	first := submitTestRequest(t, ctx, b)
	second := submitTestRequest(t, ctx, b)

	// The peer stays connected but never sends a response.
	require.NoError(t, first.conn.nc.SetReadDeadline(time.Now().Add(-time.Second)))
	err := first.withReader(ctx, readTestResponse)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.ErrorIs(t, second.withReader(ctx, unexpectedRead), err)
	require.NotSame(t, first.conn, submitTestRequest(t, ctx, b).conn)
}

func TestPipelineReadFailureWhileWriterAcquired(t *testing.T) {
	ctx, b, peer := newTestPipeline(t)
	first := submitTestRequest(t, ctx, b)
	require.NoError(t, peer.CloseWrite())

	_, err := b.withWriter(ctx, func(w *bufio.Writer) error {
		require.NoError(t, writeTestRequest(w))
		require.ErrorIs(t, first.withReader(ctx, readTestResponse), io.EOF)
		return nil // Flush must fail after the reader closes the connection.
	})
	require.ErrorIs(t, err, net.ErrClosed)

	fresh := submitTestRequest(t, ctx, b)
	require.NotSame(t, first.conn, fresh.conn)
}

func TestPipelineConcurrentReadAndWriteFailure(t *testing.T) {
	ctx, b, _ := newTestPipeline(t)
	first := submitTestRequest(t, ctx, b)
	readErr := make(chan error, 1)
	_, writeErr := b.withWriter(ctx, func(w *bufio.Writer) error {
		require.NoError(t, writeTestRequest(w))
		require.NoError(t, first.conn.nc.Close())
		go func() { readErr <- first.withReader(ctx, readTestResponse) }()
		return nil
	})

	require.ErrorIs(t, writeErr, net.ErrClosed)
	require.ErrorIs(t, <-readErr, net.ErrClosed)
	require.True(t, first.conn.failed.Load())
	require.Len(t, b.queue, 1)
}

func TestPipelineWriterErrorDiscardsBufferedCommand(t *testing.T) {
	ctx, b, _ := newTestPipeline(t)
	aborted := errors.New("aborted write")
	old, err := b.acquire(ctx)
	require.NoError(t, err)
	b.release(old)
	p, err := b.withWriter(ctx, func(w *bufio.Writer) error {
		require.NoError(t, writeTestRequest(w))
		return aborted
	})
	require.ErrorIs(t, err, aborted)
	require.Nil(t, p)
	require.True(t, old.failed.Load())
	require.NotSame(t, old, submitTestRequest(t, ctx, b).conn)
}

func TestPipelineFailedRedialPreservesPoolCapacity(t *testing.T) {
	ctx, b, _ := newTestPipeline(t)
	p := submitTestRequest(t, ctx, b)
	require.NoError(t, p.conn.nc.Close())
	_, err := b.withWriter(ctx, writeTestRequest)
	require.ErrorIs(t, err, net.ErrClosed)
	require.True(t, p.conn.failed.Load())

	addr := b.addr
	b.addr = &net.TCPAddr{Port: -1}
	_, err = b.acquire(ctx)
	require.Error(t, err)
	require.Len(t, b.queue, 1)

	b.addr = addr
	fresh := submitTestRequest(t, ctx, b)
	require.NotSame(t, p.conn, fresh.conn)
}
