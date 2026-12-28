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
