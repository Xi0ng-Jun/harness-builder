package examproto

import (
	"context"
	"errors"
	"io"
	"sync"
)

// ErrConnBroken is returned for requests on a connection that was closed,
// cancelled or desynchronized by an earlier failure.
var ErrConnBroken = errors.New("exam connection closed")

// Response is a final ok or error reply.
type Response struct {
	ID   uint64
	Type string
	Body []byte // canonical JSON object
}

// Decode strictly decodes the body into v.
func (r Response) Decode(v any) error { return decodeStrict(r.Body, v) }

// Conn is the client side of a connection: one request in flight at a time,
// ids increasing from 1. A server error response is returned as *Error and
// leaves the connection usable; any other failure, including context
// cancellation (which closes the transport), breaks it.
type Conn struct {
	mu     sync.Mutex
	rw     io.ReadWriteCloser
	lastID uint64
	broken bool
}

// NewConn takes ownership of rw.
func NewConn(rw io.ReadWriteCloser) *Conn { return &Conn{rw: rw} }

// Close closes the transport. It may be called concurrently with a request.
func (c *Conn) Close() error { return c.rw.Close() }

// Request sends a request and returns the final reply.
func (c *Conn) Request(ctx context.Context, typ string, body any) (Response, error) {
	return c.exchange(ctx, typ, body, nil)
}

// Call sends a request and strictly decodes an ok reply into out (if not nil).
func (c *Conn) Call(ctx context.Context, typ string, body, out any) error {
	resp, err := c.Request(ctx, typ, body)
	if err != nil || out == nil {
		return err
	}
	if err := resp.Decode(out); err != nil {
		c.fail()
		return err
	}
	return nil
}

// Stream sends a request (normally sit) and passes each event to onEvent
// until the final reply. An onEvent error stops reading and breaks the
// connection, since the remaining events are not consumed.
func (c *Conn) Stream(ctx context.Context, typ string, body any, onEvent func(SignedRecord) error) (Response, error) {
	if onEvent == nil {
		return Response{}, errors.New("stream needs an event callback")
	}
	return c.exchange(ctx, typ, body, onEvent)
}

func (c *Conn) fail() {
	c.mu.Lock()
	c.broken = true
	c.mu.Unlock()
	c.rw.Close()
}

func (c *Conn) exchange(ctx context.Context, typ string, body any, onEvent func(SignedRecord) error) (Response, error) {
	if !isRequest(typ) {
		return Response{}, errors.New("not an exam request type")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.broken {
		return Response{}, ErrConnBroken
	}
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	id := c.lastID + 1
	payload, err := EncodeMessage(id, typ, body)
	if err != nil {
		return Response{}, err
	}
	c.lastID = id
	stop := context.AfterFunc(ctx, func() { c.rw.Close() })
	resp, err := c.roundTrip(id, payload, onEvent)
	if !stop() {
		c.broken = true
		return Response{}, ctx.Err()
	}
	var remote *Error
	if err != nil && (!errors.As(err, &remote) || resp.ID == 0) {
		c.broken = true
		c.rw.Close()
	}
	return resp, err
}

func (c *Conn) roundTrip(id uint64, payload []byte, onEvent func(SignedRecord) error) (Response, error) {
	if err := WriteFrame(c.rw, payload); err != nil {
		return Response{}, err
	}
	for {
		m, err := ReadMessage(c.rw)
		if err == io.EOF {
			return Response{}, io.ErrUnexpectedEOF
		}
		if err != nil {
			return Response{}, err
		}
		// id 0 carries a connection-level error from the server.
		if m.ID != id && !(m.ID == 0 && m.Type == TypeError) {
			return Response{}, protoErr("reply to a different request")
		}
		resp := Response{ID: m.ID, Type: m.Type, Body: m.Body}
		switch m.Type {
		case TypeOK:
			return resp, nil
		case TypeError:
			e, err := decodeError(m)
			if err != nil {
				return Response{}, err
			}
			return resp, e
		case TypeEvent:
			if onEvent == nil {
				return Response{}, protoErr("unexpected event")
			}
			var sr SignedRecord
			if err := m.Decode(&sr); err != nil {
				return Response{}, err
			}
			if err := onEvent(sr); err != nil {
				return Response{}, err
			}
		default:
			return Response{}, protoErr("unexpected request from server")
		}
	}
}
