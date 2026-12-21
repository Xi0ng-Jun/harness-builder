package examproto

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

func frame(payload string) []byte {
	b := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(b, uint32(len(payload)))
	copy(b[4:], payload)
	return b
}

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteMessage(&buf, 7, TypeHello, HelloRequest{ClientNonce: mustNonce(t)}); err != nil {
		t.Fatal(err)
	}
	if err := WriteMessage(&buf, 8, TypeDescribe, nil); err != nil {
		t.Fatal(err)
	}
	m, err := ReadMessage(&buf)
	if err != nil || m.ID != 7 || m.Type != TypeHello {
		t.Fatalf("got %+v, %v", m, err)
	}
	if _, err := DecodeRequest(m); err != nil {
		t.Fatal(err)
	}
	m, err = ReadMessage(&buf)
	if err != nil || m.ID != 8 || string(m.Body) != "{}" {
		t.Fatalf("got %+v, %v", m, err)
	}
	if _, err := ReadMessage(&buf); err != io.EOF {
		t.Fatalf("clean end: %v", err)
	}
}

func TestEncodeIsCanonical(t *testing.T) {
	raw, err := EncodeMessage(3, TypeStart, StartRequest{
		Request: "r1",
		Plan:    map[string]any{"b": json.Number("2.0"), "a": "<&>"},
		Start:   map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"body":{"plan":{"a":"<&>","b":2.0},"request":"r1","start":{}},"id":3,"protocol":1,"type":"start"}`
	if string(raw) != want {
		t.Fatalf("got %s", raw)
	}
	if _, err := EncodeMessage(1, "launch", nil); err == nil {
		t.Fatal("unknown type encoded")
	}
}

func TestReadFrameLimits(t *testing.T) {
	var head [4]byte
	binary.BigEndian.PutUint32(head[:], MaxFrame+1)
	if _, err := ReadFrame(bytes.NewReader(head[:])); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversize: %v", err)
	}
	if err := WriteFrame(io.Discard, make([]byte, MaxFrame+1)); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversize write: %v", err)
	}
	if err := WriteFrame(io.Discard, nil); !errors.Is(err, ErrProtocol) {
		t.Fatalf("empty write: %v", err)
	}
	if _, err := ReadFrame(bytes.NewReader(frame(""))); !errors.Is(err, ErrProtocol) {
		t.Fatalf("empty frame: %v", err)
	}
	if _, err := ReadFrame(bytes.NewReader([]byte{0, 0})); err != io.ErrUnexpectedEOF {
		t.Fatalf("truncated header: %v", err)
	}
	if _, err := ReadFrame(bytes.NewReader(frame(`{"a":1}`)[:8])); err != io.ErrUnexpectedEOF {
		t.Fatalf("truncated payload: %v", err)
	}
	if _, err := ReadFrame(bytes.NewReader(nil)); err != io.EOF {
		t.Fatalf("empty stream: %v", err)
	}
	big := make([]byte, MaxFrame)
	for i := range big {
		big[i] = ' '
	}
	var buf bytes.Buffer
	if err := WriteFrame(&buf, big); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadFrame(&buf); err != nil || len(got) != MaxFrame {
		t.Fatalf("max frame: %d %v", len(got), err)
	}
}

func TestDecodeMessageRejects(t *testing.T) {
	nonce := mustNonce(t)
	cases := map[string]string{
		"not json":       `{"body":`,
		"array":          `[1]`,
		"non-canonical":  `{"body":{}, "id":1,"protocol":1,"type":"describe"}`,
		"key order":      `{"id":1,"body":{},"protocol":1,"type":"describe"}`,
		"duplicate key":  `{"body":{},"id":1,"id":1,"protocol":1,"type":"describe"}`,
		"protocol 2":     `{"body":{},"id":1,"protocol":2,"type":"describe"}`,
		"protocol 1.0":   `{"body":{},"id":1,"protocol":1.0,"type":"describe"}`,
		"protocol str":   `{"body":{},"id":1,"protocol":"1","type":"describe"}`,
		"unknown type":   `{"body":{},"id":1,"protocol":1,"type":"launch"}`,
		"extra key":      `{"body":{},"extra":1,"id":1,"protocol":1,"type":"describe"}`,
		"missing body":   `{"id":1,"protocol":1,"type":"describe"}`,
		"negative id":    `{"body":{},"id":-1,"protocol":1,"type":"describe"}`,
		"float id":       `{"body":{},"id":1.5,"protocol":1,"type":"describe"}`,
		"huge id":        `{"body":{},"id":18446744073709551616,"protocol":1,"type":"describe"}`,
		"body not obj":   `{"body":[],"id":1,"protocol":1,"type":"describe"}`,
		"invalid utf8":   "{\"body\":{},\"id\":1,\"protocol\":1,\"type\":\"\xff\"}",
		"replaced nonce": `{"body":{"client_nonce":"` + nonce + `"},"id":1,"protocol":1,"type":"helo"}`,
	}
	for name, raw := range cases {
		if _, err := ReadMessage(bytes.NewReader(frame(raw))); !errors.Is(err, ErrProtocol) {
			t.Errorf("%s: accepted (%v)", name, err)
		}
	}
}

func TestDecodeRequestStrict(t *testing.T) {
	nonce := mustNonce(t)
	hash := strings.Repeat("a", 64)
	bad := map[string]string{
		"unknown field":   `{"client_nonce":"` + nonce + `","x":1}`,
		"case variant":    `{"Client_nonce":"` + nonce + `"}`,
		"missing field":   `{}`,
		"wrong type":      `{"client_nonce":5}`,
		"short nonce":     `{"client_nonce":"AAAA"}`,
		"null nonce":      `{"client_nonce":null}`,
		"put no size":     `{"hash":"` + hash + `"}`,
		"put neg size":    `{"hash":"` + hash + `","size":-1}`,
		"put upper hash":  `{"hash":"` + strings.Repeat("A", 64) + `","size":1}`,
		"put float size":  `{"hash":"` + hash + `","size":1.5}`,
		"sit bad ref":     `{"exam_ref":"../x","since":0}`,
		"start null plan": `{"plan":null,"request":"r","start":{}}`,
		"describe extra":  `{"x":1}`,
		"chunk bad b64":   `{"data":"***","hash":"` + hash + `","offset":0}`,
	}
	types := map[string]string{
		"put no size": TypePutBegin, "put neg size": TypePutBegin, "put upper hash": TypePutBegin,
		"put float size": TypePutBegin, "sit bad ref": TypeSit, "start null plan": TypeStart,
		"describe extra": TypeDescribe, "chunk bad b64": TypePutChunk,
	}
	for name, body := range bad {
		typ := types[name]
		if typ == "" {
			typ = TypeHello
		}
		m := Message{ID: 1, Type: typ, Body: mustCanon(t, body)}
		if _, err := DecodeRequest(m); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, typ := range []string{TypeOK, TypeError, TypeEvent} {
		if _, err := DecodeRequest(Message{ID: 1, Type: typ, Body: []byte("{}")}); err == nil {
			t.Errorf("%s accepted as request", typ)
		}
	}
	m := Message{ID: 1, Type: TypePutChunk, Body: mustCanon(t, `{"data":"aGk=","hash":"`+hash+`","offset":3}`)}
	got, err := DecodeRequest(m)
	if err != nil {
		t.Fatal(err)
	}
	if c := got.(PutChunkRequest); string(c.Data) != "hi" || c.Offset != 3 {
		t.Fatalf("chunk %+v", c)
	}
}

func mustCanon(t *testing.T, s string) []byte {
	t.Helper()
	b, err := canonicalJSON([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustNonce(t *testing.T) string {
	t.Helper()
	n, err := NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	return n
}
