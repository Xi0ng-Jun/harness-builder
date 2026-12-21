package examproto

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseBackend(t *testing.T) {
	b, err := ParseBackend("unix:/tmp/hb-exam.sock")
	if err != nil || b.Kind != "unix" || b.Path != "/tmp/hb-exam.sock" || b.String() != "unix:/tmp/hb-exam.sock" {
		t.Fatalf("valid unix: %+v %v", b, err)
	}
	for _, target := range []string{"hbexam@exam.example.org", "exam-01.local"} {
		b, err := ParseBackend("ssh:" + target)
		if err != nil || b.Kind != "ssh" || b.Target != target || b.String() != "ssh:"+target {
			t.Fatalf("valid ssh %q: %+v %v", target, b, err)
		}
	}
	longPath := "unix:/" + strings.Repeat("a", maxSocketPath)
	for _, bad := range []string{
		"",
		"http://127.0.0.1:8080",
		"unix:relative.sock",
		"unix:/",
		"unix:/tmp/../bad.sock",
		"unix:/tmp/has space.sock",
		longPath,
		"ssh:",
		"ssh:-oProxyCommand=x",
		"ssh:user@-badhost",
		"ssh:user@host;id",
		"ssh:user@host$(id)",
	} {
		if _, err := ParseBackend(bad); err == nil {
			t.Errorf("ParseBackend(%q) accepted", bad)
		}
	}
}

func TestClassify(t *testing.T) {
	m1 := "0123456789abcdef0123456789abcdef"
	m2 := "fedcba9876543210fedcba9876543210"
	cases := []struct {
		srv, cli Identity
		want     string
	}{
		{Identity{1000, m1}, Identity{1000, m1}, DomainSameUserTest},
		{Identity{1001, m1}, Identity{1000, m1}, DomainSeparateUID},
		{Identity{1000, m1}, Identity{1000, m2}, DomainRemote},
		{Identity{1000, ""}, Identity{1000, m1}, DomainSameUserTest},
		{Identity{1001, ""}, Identity{1000, m1}, DomainSeparateUID},
		{Identity{1000, m1}, Identity{1000, ""}, DomainSameUserTest},
	}
	for _, tc := range cases {
		if got := Classify(tc.srv, tc.cli); got != tc.want {
			t.Errorf("Classify(%+v, %+v) = %q, want %q", tc.srv, tc.cli, got, tc.want)
		}
	}
}

func TestUnixPeerCred(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "exam.sock")
	ln, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := Listen("relative.sock"); err == nil {
		t.Fatal("Listen accepted relative path")
	}
	done := make(chan Peer, 1)
	errCh := make(chan error, 1)
	go func() {
		c, peer, err := ln.Accept()
		if err != nil {
			errCh <- err
			return
		}
		c.Close()
		done <- peer
	}()
	conn, err := DialUnix(context.Background(), sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	select {
	case err := <-errCh:
		t.Fatal(err)
	case peer := <-done:
		if peer.UID != os.Geteuid() {
			t.Fatalf("peer uid %d != euid %d", peer.UID, os.Geteuid())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for peercred")
	}
}

func TestConnServeRoundTripAndStreaming(t *testing.T) {
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	fp := Fingerprint(key.Public().(ed25519.PublicKey))
	token, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	tokenHash := HashToken(token)
	var clientNonce, serverNonce string
	objHash := strings.Repeat("a", 64)

	handler := HandlerFunc(func(ctx context.Context, req Request, emit func(SignedRecord) error) (any, error) {
		switch req.Type {
		case TypeHello:
			h := req.Body.(HelloRequest)
			clientNonce = h.ClientNonce
			serverNonce, _ = NewNonce()
			ok := HelloOK{Engine: "test", Domain: Domain{Kind: DomainSameUserTest, UID: os.Geteuid()}, ServerNonce: serverNonce}
			if err := SignHello(key, &ok, clientNonce); err != nil {
				return nil, err
			}
			return ok, nil
		case TypeAuth:
			a := req.Body.(AuthRequest)
			if !VerifyMAC(tokenHash, clientNonce, serverNonce, a.MAC) {
				return nil, Errorf(CodeAuthFailed, "bad mac")
			}
			return AuthOK{Grant: a.Grant, Pack: objHash, UsesLeft: 1}, nil
		case TypePutBegin:
			return PutOK{Present: false}, nil
		case TypePutChunk:
			return PutOK{Present: false}, nil
		case TypePutEnd:
			return PutOK{Present: true}, nil
		case TypeStart:
			sr, _ := Sign(key, map[string]any{"kind": "exam_started", "server_seq": json.Number("1")})
			return StartOK{ExamRef: "e001", SignedRecord: sr}, nil
		case TypeSit:
			for i := 1; i <= 2; i++ {
				sr, _ := Sign(key, map[string]any{"kind": "slot_result", "server_seq": json.Number(string(rune('1' + i)))})
				if err := emit(sr); err != nil {
					return nil, err
				}
			}
			return Sign(key, map[string]any{"kind": "exam_finished", "server_seq": json.Number("4")})
		case TypeStatus:
			return nil, Errorf(CodeNotFound, "no such exam")
		}
		return nil, Errorf(CodeProtocol, "unexpected")
	})

	cSide, sSide := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srvDone := make(chan error, 1)
	go func() { srvDone <- Serve(ctx, sSide, handler, 5*time.Second) }()

	c := NewConn(cSide)
	defer c.Close()

	cn, _ := NewNonce()
	var hello HelloOK
	if err := c.Call(ctx, TypeHello, HelloRequest{ClientNonce: cn}, &hello); err != nil {
		t.Fatal(err)
	}
	pub, err := VerifyHello(hello, cn, fp)
	if err != nil {
		t.Fatal(err)
	}
	mac, err := ClientMAC(token, cn, hello.ServerNonce)
	if err != nil {
		t.Fatal(err)
	}
	var auth AuthOK
	if err := c.Call(ctx, TypeAuth, AuthRequest{Grant: "g0123456789abcdef", MAC: mac}, &auth); err != nil || auth.UsesLeft != 1 {
		t.Fatal(auth, err)
	}
	var put PutOK
	if err := c.Call(ctx, TypePutBegin, PutBeginRequest{Hash: objHash, Size: 3}, &put); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, TypePutChunk, PutChunkRequest{Hash: objHash, Offset: 0, Data: []byte("abc")}, &put); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(ctx, TypePutEnd, PutEndRequest{Hash: objHash}, &put); err != nil || !put.Present {
		t.Fatal(put, err)
	}
	var started StartOK
	if err := c.Call(ctx, TypeStart, StartRequest{Request: "req1", Plan: map[string]any{}, Start: map[string]any{}}, &started); err != nil || started.ExamRef != "e001" {
		t.Fatal(started, err)
	}
	// Server error keeps connection usable.
	if _, err := c.Request(ctx, TypeStatus, StatusRequest{ExamRef: "missing"}); err == nil {
		t.Fatal("expected error")
	} else if perr, ok := err.(*Error); !ok || perr.Code != CodeNotFound {
		t.Fatalf("unexpected error: %v", err)
	}
	var events []SignedRecord
	resp, err := c.Stream(ctx, TypeSit, SitRequest{ExamRef: "e001", Since: 0}, func(sr SignedRecord) error {
		if err := VerifyRecord(pub, sr); err != nil {
			return err
		}
		events = append(events, sr)
		return nil
	})
	if err != nil || len(events) != 2 {
		t.Fatal(len(events), err)
	}
	var fin SignedRecord
	if err := resp.Decode(&fin); err != nil || VerifyRecord(pub, fin) != nil || fin.Record["kind"] != "exam_finished" {
		t.Fatal(fin, err)
	}
	c.Close()
	if err := <-srvDone; err != nil {
		t.Fatalf("server exit: %v", err)
	}
}

func TestConnContextCancel(t *testing.T) {
	cSide, sSide := net.Pipe()
	defer sSide.Close()
	c := NewConn(cSide)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := c.Request(ctx, TypeDescribe, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want DeadlineExceeded", err)
	}
	if _, err := c.Request(context.Background(), TypeDescribe, nil); !errors.Is(err, ErrConnBroken) {
		t.Fatalf("after cancel got %v, want ErrConnBroken", err)
	}
}
