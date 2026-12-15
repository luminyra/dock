package dock

import (
	"bufio"
	"context"
	"crypto/rand"
	json "encoding/json/v2"
	"errors"
	"io"
	"sync"
)

// ServeStdio serves the stdio transport: newline-delimited JSON-RPC
// messages read from in and written to out, typically os.Stdin and
// os.Stdout of a process an MCP client started. Log to stderr, never to
// out.
//
// The caller is the principal Identity finds in ctx, for every message;
// use [Static] for a local server. Requests run concurrently;
// notifications/cancelled cancels one, in every protocol revision, and
// progress notifications are always delivered. ServeStdio returns nil when
// in ends, after running requests finish, the cause of ctx when ctx ends
// first, after cancelling running requests, and an error when reading or
// writing fails or a line exceeds Options.MaxBodyBytes.
func (s *Server) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	p, err := s.identity.Principal(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	c := &stdioConn{s: s, ctx: ctx, out: out, principal: p, scope: "c:" + rand.Text()}
	lines := make(chan []byte)
	readErr := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(in)
		sc.Buffer(make([]byte, 0, min(64<<10, s.maxBody)), int(s.maxBody))
		for sc.Scan() {
			select {
			case lines <- append([]byte(nil), sc.Bytes()...):
			case <-ctx.Done():
				return
			}
		}
		readErr <- sc.Err()
	}()
	defer c.wg.Wait()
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
			if len(line) == 0 {
				continue
			}
			c.handle(line)
			if err := c.writeErr(); err != nil {
				cancel(err)
				return err
			}
		}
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
	data, err := json.Marshal(v)
	if err != nil { // only dock's own types are written
		panic(err)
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
	for i, m := range msgs {
		switch {
		case m.kind == 0:
			responses[i] = new(newResponse(nil, nil, m.invalid))
		case m.kind == kindRequest && m.method == methodInitialize:
			responses[i] = new(newResponse(m.id, nil, rpcErr(CodeInvalidRequest, "initialize must not be part of a batch")))
		case m.kind == kindRequest:
			wg.Go(func() {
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
