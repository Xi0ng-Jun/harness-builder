// Package examproto is the wire layer between a development checkout and an
// independent exam domain (docs/exam-domain.md): length-prefixed canonical
// JSON frames, typed messages, ed25519 signed records, grant authentication
// and the unix-socket, stdio and ssh transports. It runs no exams itself.
package examproto

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"

	"harness-builder/internal/identity"
)

const (
	// Protocol is the only wire protocol version this package speaks.
	Protocol = 1
	// MaxFrame bounds the JSON payload of a single frame.
	MaxFrame = 8 << 20
)

var (
	// ErrProtocol marks every malformed or unexpected frame or message.
	ErrProtocol = errors.New("exam protocol violation")
	// ErrFrameTooLarge is returned for frames above MaxFrame.
	ErrFrameTooLarge = fmt.Errorf("%w: frame exceeds 8 MiB", ErrProtocol)
)

func protoErr(msg string) error { return fmt.Errorf("%w: %s", ErrProtocol, msg) }

// ReadFrame reads one frame. It returns io.EOF only when the stream ends
// cleanly between frames and io.ErrUnexpectedEOF for a truncated frame.
func ReadFrame(r io.Reader) ([]byte, error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(head[:])
	if n == 0 {
		return nil, protoErr("empty frame")
	}
	if n > MaxFrame {
		return nil, ErrFrameTooLarge
	}
	// Grow with the data actually received instead of trusting the header.
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(io.LimitReader(r, int64(n))); err != nil {
		return nil, err
	}
	if buf.Len() != int(n) {
		return nil, io.ErrUnexpectedEOF
	}
	return buf.Bytes(), nil
}

// WriteFrame writes the length prefix and payload in a single Write call.
func WriteFrame(w io.Writer, payload []byte) error {
	if len(payload) == 0 {
		return protoErr("empty frame")
	}
	if len(payload) > MaxFrame {
		return ErrFrameTooLarge
	}
	buf := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(buf, uint32(len(payload)))
	copy(buf[4:], payload)
	_, err := w.Write(buf)
	return err
}

// Message is a decoded envelope. Body holds the canonical JSON of the body
// object; use Decode or DecodeRequest to obtain a typed value.
type Message struct {
	ID   uint64
	Type string
	Body json.RawMessage
}

// Decode strictly decodes the body into v.
func (m Message) Decode(v any) error { return decodeStrict(m.Body, v) }

// EncodeMessage builds the canonical envelope for a typed body. A nil body
// encodes as an empty object.
func EncodeMessage(id uint64, typ string, body any) ([]byte, error) {
	if !knownType(typ) {
		return nil, errors.New("unknown exam message type")
	}
	if body == nil {
		body = struct{}{}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode %s body: %w", typ, err)
	}
	v, err := identity.Decode(raw)
	if err != nil {
		return nil, fmt.Errorf("encode %s body: %w", typ, err)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("encode %s body: not a JSON object", typ)
	}
	return identity.Canonical(map[string]any{
		"protocol": Protocol,
		"id":       json.Number(strconv.FormatUint(id, 10)),
		"type":     typ,
		"body":     obj,
	})
}

// DecodeMessage parses a frame payload. It requires canonical JSON, exactly
// the four envelope keys, protocol 1, a known type and an object body.
func DecodeMessage(raw []byte) (Message, error) {
	v, err := identity.Decode(raw)
	if err != nil {
		return Message{}, protoErr("malformed JSON")
	}
	canon, err := identity.Canonical(v)
	if err != nil || !bytes.Equal(canon, raw) {
		return Message{}, protoErr("frame is not canonical JSON")
	}
	env, ok := v.(map[string]any)
	if !ok || len(env) != 4 {
		return Message{}, protoErr("malformed envelope")
	}
	if p, ok := env["protocol"].(json.Number); !ok || p != "1" {
		return Message{}, protoErr("unsupported protocol version")
	}
	idn, ok := env["id"].(json.Number)
	if !ok {
		return Message{}, protoErr("malformed message id")
	}
	id, err := strconv.ParseUint(string(idn), 10, 64)
	if err != nil {
		return Message{}, protoErr("malformed message id")
	}
	typ, ok := env["type"].(string)
	if !ok || !knownType(typ) {
		return Message{}, protoErr("unknown message type")
	}
	body, ok := env["body"].(map[string]any)
	if !ok {
		return Message{}, protoErr("message body is not an object")
	}
	bodyRaw, err := identity.Canonical(body)
	if err != nil {
		return Message{}, protoErr("malformed message body")
	}
	return Message{ID: id, Type: typ, Body: bodyRaw}, nil
}

// ReadMessage reads and decodes one frame.
func ReadMessage(r io.Reader) (Message, error) {
	raw, err := ReadFrame(r)
	if err != nil {
		return Message{}, err
	}
	return DecodeMessage(raw)
}

// WriteMessage encodes and writes one frame.
func WriteMessage(w io.Writer, id uint64, typ string, body any) error {
	raw, err := EncodeMessage(id, typ, body)
	if err != nil {
		return err
	}
	return WriteFrame(w, raw)
}

// decodeStrict rejects unknown, missing, misnamed (case variant) and
// mistyped fields by requiring that v re-encodes to exactly the input.
func decodeStrict(raw []byte, v any) error {
	bad := protoErr("malformed message body")
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil || d.More() {
		return bad
	}
	want, err := canonicalJSON(raw)
	if err != nil {
		return bad
	}
	again, err := json.Marshal(v)
	if err != nil {
		return bad
	}
	got, err := canonicalJSON(again)
	if err != nil || !bytes.Equal(got, want) {
		return bad
	}
	return nil
}

func canonicalJSON(raw []byte) ([]byte, error) {
	v, err := identity.Decode(raw)
	if err != nil {
		return nil, err
	}
	return identity.Canonical(v)
}
