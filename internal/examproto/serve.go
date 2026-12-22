package examproto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// DefaultIdleTimeout bounds how long Serve waits for the next request or for
// a reply to drain to the client.
const DefaultIdleTimeout = 10 * time.Minute

// ErrIdleTimeout is returned by Serve when the peer stays silent too long.
var ErrIdleTimeout = errors.New("exam connection idle timeout")

// Request is a decoded request; Body is the typed value from DecodeRequest.
type Request struct {
	ID   uint64
	Type string
	Body any
}

// Handler serves the requests of one connection, in order. It returns the
// ok body, or an error: *Error is sent as is, anything else is reported to
// the client as INTERNAL without its text. emit sends a signed event and is
// only permitted for sit.
type Handler interface {
	Handle(ctx context.Context, req Request, emit func(SignedRecord) error) (any, error)
}

// HandlerFunc adapts a function to Handler.
type HandlerFunc func(ctx context.Context, req Request, emit func(SignedRecord) error) (any, error)

func (f HandlerFunc) Handle(ctx context.Context, req Request, emit func(SignedRecord) error) (any, error) {
	return f(ctx, req, emit)
}

// Serve runs the server loop until the client disconnects (nil), the
// context ends, the peer idles longer than idle (<= 0 means
// DefaultIdleTimeout) or the peer violates the protocol, which is answered
// with a PROTOCOL error before the connection closes. Serve closes rw.
func Serve(ctx context.Context, rw io.ReadWriteCloser, h Handler, idle time.Duration) error {
	if idle <= 0 {
		idle = DefaultIdleTimeout
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer rw.Close()
	stop := context.AfterFunc(ctx, func() { rw.Close() })
	defer stop()

	s := server{rw: rw, idle: idle}
	var last uint64
	for {
		var m Message
		err := s.within(func() (err error) { m, err = ReadMessage(rw); return })
		switch {
		case err == io.EOF:
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, ErrProtocol):
			s.reply(0, TypeError, Errorf(CodeProtocol, "malformed frame"))
			return err
		case err != nil:
			return err
		}
		if m.ID <= last {
			s.reply(m.ID, TypeError, Errorf(CodeProtocol, "request ids must increase"))
			return protoErr("non-increasing request id")
		}
		last = m.ID
		body, err := DecodeRequest(m)
		if err != nil {
			s.reply(m.ID, TypeError, Errorf(CodeProtocol, "malformed request"))
			return err
		}
		emit := func(sr SignedRecord) error {
			// sit streams settled slots; close first replays the slots the
			// client has not mirrored so both sides close on the same rows.
			if m.Type != TypeSit && m.Type != TypeClose {
				return errors.New("events are only sent for sit and close")
			}
			return s.reply(m.ID, TypeEvent, sr)
		}
		result, herr := h.Handle(ctx, Request{ID: m.ID, Type: m.Type, Body: body}, emit)
		if err := s.answer(m.ID, result, herr); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
	}
}

type server struct {
	rw   io.ReadWriteCloser
	idle time.Duration
}

// within runs f with a watchdog that closes the transport after s.idle.
func (s server) within(f func() error) error {
	t := time.AfterFunc(s.idle, func() { s.rw.Close() })
	err := f()
	if !t.Stop() {
		return ErrIdleTimeout
	}
	return err
}

func (s server) reply(id uint64, typ string, body any) error {
	payload, err := EncodeMessage(id, typ, body)
	if err != nil {
		return err
	}
	return s.within(func() error { return WriteFrame(s.rw, payload) })
}

func (s server) answer(id uint64, result any, herr error) error {
	if herr == nil {
		payload, err := EncodeMessage(id, TypeOK, result)
		if err == nil {
			return s.within(func() error { return WriteFrame(s.rw, payload) })
		}
		herr = fmt.Errorf("encode reply: %w", err)
	}
	var e *Error
	if !errors.As(herr, &e) || e.validate() != nil {
		e = &Error{Code: CodeInternal, Message: "internal error"}
	}
	return s.reply(id, TypeError, e)
}
