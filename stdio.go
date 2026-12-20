package dock

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// ServeStdio serves the stdio transport: newline-delimited JSON-RPC
// messages read from in and written to out, typically os.Stdin and
// os.Stdout of a process an MCP client started. Log to stderr, never to
// out.
//
// The caller is the principal Identity finds in ctx, for every message;
// use [Static] for a local server. Requests run concurrently;
// notifications/cancelled cancels one, in every protocol revision, and
// progress notifications are always delivered. A line longer than
// Options.MaxBodyBytes is skipped and answered with an invalid-request
// error. ServeStdio returns nil when in ends, after running requests
// finish, the cause of ctx when ctx ends first, after cancelling running
// requests, and an error when reading or writing fails.
//
// When ctx ends while a read is blocked, ServeStdio interrupts it with a
// past read deadline if in supports SetReadDeadline, as a net.Conn or a
// pipe from os.Pipe does, and clears the deadline before returning. Otherwise the reading
// goroutine exits when the next read on in returns.
func (s *Server) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	p, err := s.identity.Principal(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	c := &stdioConn{s: s, ctx: ctx, out: out, principal: p, scope: "c:" + rand.Text()}
	lines := make(chan []byte) // nil for a line beyond the limit
	readErr := make(chan error, 1)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		r := bufio.NewReaderSize(in, int(min(64<<10, max(s.maxBody, 16))))
		for {
			line, long, err := readLine(r, s.maxBody)
			if long || len(line) > 0 {
				select {
				case lines <- line:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				if err == io.EOF {
					err = nil
				}
				readErr <- err
				return
			}
		}
	}()
	defer c.wg.Wait()
	defer func() {
		if d, ok := in.(interface{ SetReadDeadline(time.Time) error }); ok {
			select {
			case <-readDone:
			default:
				if d.SetReadDeadline(time.Now()) == nil {
					<-readDone
					_ = d.SetReadDeadline(time.Time{})
				}
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case err := <-readErr:
			if err == nil {
				err = c.writeErr()
			}
			return err
		case line := <-lines:
			if line == nil {
				c.write(newResponse(nil, nil, rpcErr(CodeInvalidRequest, fmt.Sprintf("message exceeds %d bytes", s.maxBody))))
			} else {
				c.handle(line)
			}
			if err := c.writeErr(); err != nil {
				cancel(err)
				return err
			}
		}
	}
}

// readLine reads a line without its "\n" or "\r\n". A line longer than
// limit is discarded and reported with long true. It returns io.EOF, with
// the last line if it lacks a newline, when r ends.
func readLine(r *bufio.Reader, limit int64) (line []byte, long bool, err error) {
	for {
		chunk, err := r.ReadSlice('\n')
		if !long {
			// Allow for the "\r\n" that is not part of the line.
			if int64(len(line)+len(chunk)) > limit+2 {
				long, line = true, nil
			} else {
				line = append(line, chunk...)
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		line = bytes.TrimSuffix(line, []byte("\n"))
		line = bytes.TrimSuffix(line, []byte("\r"))
		if int64(len(line)) > limit {
			long, line = true, nil
		}
		return line, long, err
	}
}

type stdioConn struct {
	s         *Server
	ctx       context.Context
	principal Principal
	scope     string
	version   string // negotiated by initialize; read only by the read loop

	wg     sync.WaitGroup
	mu     sync.Mutex
	out    io.Writer
	failed error
}

func (c *stdioConn) write(v any) bool {
	data, ok := encodeMessage(v)
	if !ok {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failed != nil {
		return false
	}
	if _, err := c.out.Write(append(data, '\n')); err != nil {
		c.failed = errors.Join(errors.New("dock: write stdio"), err)
		return false
	}
	return true
}

func (c *stdioConn) writeErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failed
}

func (c *stdioConn) exchange(version string) *exchange {
	return &exchange{version: version, principal: c.principal, scope: c.scope,
		send: func(n wireNotification) bool { return c.write(n) }}
}

func (c *stdioConn) legacyVersion() string {
	if c.version == "" {
		return assumedVersionWithoutHdr
	}
	return c.version
}

func (c *stdioConn) handle(line []byte) {
	msgs, batch, e := decodeBody(line)
	if e != nil {
		c.write(newResponse(nil, nil, e))
		return
	}
	if batch {
		c.batch(msgs)
		return
	}
	m := msgs[0]
	switch {
	case m.kind == 0:
		c.write(newResponse(nil, nil, m.invalid))
	case m.kind == kindRequest && m.method == methodInitialize:
		if m.invalid != nil {
			c.write(newResponse(m.id, nil, m.invalid))
			return
		}
		res, v, e := c.s.initialize(m.params)
		if e == nil {
			c.version = v
			c.write(newResponse(m.id, res, nil))
			return
		}
		c.write(newResponse(m.id, nil, e))
	default:
		version := c.legacyVersion()
		if meta := readMeta(m.params); meta.ProtocolVersion != nil {
			if e := checkModern(m, meta); e != nil {
				if m.kind == kindRequest {
					c.write(newResponse(m.id, nil, e))
				}
				return
			}
			version = *meta.ProtocolVersion
		}
		x := c.exchange(version)
		if m.kind != kindRequest {
			c.s.notify(x, m)
			return
		}
		c.wg.Go(func() {
			res, e := c.s.dispatch(c.ctx, x, m)
			if e == nil || e.Code != CodeRequestCancelled {
				c.write(newResponse(m.id, res, e))
			}
		})
	}
}

func (c *stdioConn) batch(msgs []message) {
	version := c.legacyVersion()
	if !allowsBatch(version) {
		c.write(newResponse(nil, nil, rpcErr(CodeInvalidRequest, "protocol version "+version+" does not allow batches")))
		return
	}
	x := c.exchange(version)
	responses := make([]*wireResponse, len(msgs))
	var wg sync.WaitGroup
	slots := make(chan struct{}, batchWorkers)
	for i, m := range msgs {
		switch {
		case m.kind == 0:
			responses[i] = new(newResponse(nil, nil, m.invalid))
		case m.kind == kindRequest && m.method == methodInitialize:
			responses[i] = new(newResponse(m.id, nil, rpcErr(CodeInvalidRequest, "initialize must not be part of a batch")))
		case m.kind == kindRequest:
			wg.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				res, e := c.s.dispatch(c.ctx, x, m)
				if e == nil || e.Code != CodeRequestCancelled {
					responses[i] = new(newResponse(m.id, res, e))
				}
			})
		case m.kind == kindNotification:
			c.s.notify(x, m)
		}
	}
	c.wg.Go(func() {
		wg.Wait()
		out := make([]wireResponse, 0, len(responses))
		for _, r := range responses {
			if r != nil {
				out = append(out, *r)
			}
		}
		if len(out) > 0 {
			c.write(out)
		}
	})
}
