package opsserver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func waitPathMapReply(t *testing.T, path string, timeout time.Duration) Reply {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			var r Reply
			if err := json.Unmarshal(raw, &r); err != nil {
				t.Fatalf("decode reply: %v", err)
			}
			return r
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
	return Reply{}
}

func TestPathMappingsTranslateArgsAndResult(t *testing.T) {
	hostState := "/host/exp/state/dev"
	hostWS := "/host/exp/state/workspace"
	var sawArgPath string
	var sawRel string

	h := HandlerFunc(func(_ context.Context, op string, args map[string]any) (map[string]any, error) {
		sawArgPath, _ = args["abs"].(string)
		sawRel, _ = args["product"].(string)
		return map[string]any{
			"run_dir": hostState + "/runs/r0001",
			"nested": []any{
				map[string]any{
					"path": hostState + "/runs/r0001/score/evidence.json",
					"work": hostWS + "/enter/p1",
				},
			},
		}, nil
	})

	dir := t.TempDir()
	srv := NewDirServer(dir, h,
		WithPollInterval(10*time.Millisecond),
		WithPathMappings(
			PathMapping{HostPrefix: hostState, ContainerPrefix: "/hb/records"},
			PathMapping{HostPrefix: hostWS, ContainerPrefix: "/hb/workspace"},
		),
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	reqPath := filepath.Join(dir, "requests", "req-1.json")
	if err := os.WriteFile(reqPath, []byte(`{"op":"run","args":{"abs":"/hb/workspace/sub/dir","product":"probes/p1"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	reply := waitPathMapReply(t, filepath.Join(dir, "responses", "req-1.json"), 2*time.Second)
	if !reply.OK {
		t.Fatalf("unexpected error: %s", reply.Error)
	}
	if sawArgPath != hostWS+"/sub/dir" {
		t.Fatalf("expected mapped host arg %q, got %q", hostWS+"/sub/dir", sawArgPath)
	}
	if sawRel != "probes/p1" {
		t.Fatalf("expected relative arg untouched, got %q", sawRel)
	}
	if got := reply.Result["run_dir"]; got != "/hb/records/runs/r0001" {
		t.Fatalf("expected container run_dir, got %v", got)
	}
	nested := reply.Result["nested"].([]any)[0].(map[string]any)
	if nested["path"] != "/hb/records/runs/r0001/score/evidence.json" {
		t.Fatalf("expected mapped nested path, got %v", nested["path"])
	}
	if nested["work"] != "/hb/workspace/enter/p1" {
		t.Fatalf("expected mapped nested work, got %v", nested["work"])
	}
}

func TestPathMappingsRejectDotDotEscapeAndPreserveEnterCommand(t *testing.T) {
	hostWS := "/host/exp/state/workspace"
	var sawEnterWork string
	var sawEnterCmd []any
	var sawSibling string

	h := HandlerFunc(func(_ context.Context, op string, args map[string]any) (map[string]any, error) {
		switch op {
		case "enter":
			sawEnterWork, _ = args["work"].(string)
			sawEnterCmd, _ = args["command"].([]any)
			return map[string]any{
				"work":    sawEnterWork,
				"command": sawEnterCmd,
			}, nil
		case "sibling":
			sawSibling, _ = args["path"].(string)
			return map[string]any{"echo": sawSibling}, nil
		default:
			t.Errorf("unexpected handler invocation for op %q with args %v", op, args)
			return map[string]any{}, nil
		}
	})

	dir := t.TempDir()
	srv := NewDirServer(dir, h,
		WithPollInterval(10*time.Millisecond),
		WithPathMappings(
			PathMapping{HostPrefix: hostWS, ContainerPrefix: "/hb/workspace"},
		),
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	// 1. Malicious .. traversal out of /hb/workspace must be refused before reaching Handler.
	escapeReq := filepath.Join(dir, "requests", "req-escape.json")
	if err := os.WriteFile(escapeReq, []byte(`{"op":"score","args":{"product":"/hb/workspace/../../etc/passwd"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	escReply := waitPathMapReply(t, filepath.Join(dir, "responses", "req-escape.json"), 2*time.Second)
	if escReply.OK {
		t.Fatalf("expected .. escape to be refused, got OK reply: %+v", escReply)
	}

	// 2. Sibling prefix /hb/workspace2/foo must NOT match /hb/workspace.
	sibReq := filepath.Join(dir, "requests", "req-sib.json")
	if err := os.WriteFile(sibReq, []byte(`{"op":"sibling","args":{"path":"/hb/workspace2/foo"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sibReply := waitPathMapReply(t, filepath.Join(dir, "responses", "req-sib.json"), 2*time.Second)
	if !sibReply.OK || sawSibling != "/hb/workspace2/foo" {
		t.Fatalf("sibling prefix collided: reply=%+v saw=%q", sibReply, sawSibling)
	}

	// 3. enter's args["work"] is mapped to host while args["command"] preserves container paths verbatim.
	enterReq := filepath.Join(dir, "requests", "req-enter.json")
	if err := os.WriteFile(enterReq, []byte(`{"op":"enter","args":{"task":"p1","work":"/hb/workspace/enter/p1","command":["/bin/sh","-c","ls /hb/workspace/harness"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	enterReply := waitPathMapReply(t, filepath.Join(dir, "responses", "req-enter.json"), 2*time.Second)
	if !enterReply.OK {
		t.Fatalf("enter request failed: %s", enterReply.Error)
	}
	if sawEnterWork != hostWS+"/enter/p1" {
		t.Fatalf("expected mapped enter work %q, got %q", hostWS+"/enter/p1", sawEnterWork)
	}
	if len(sawEnterCmd) != 3 || sawEnterCmd[2] != "ls /hb/workspace/harness" {
		t.Fatalf("enter command argv was corrupted into host paths: %v", sawEnterCmd)
	}
	if enterReply.Result["work"] != "/hb/workspace/enter/p1" {
		t.Fatalf("expected enter result work mapped back to container, got %v", enterReply.Result["work"])
	}
}
