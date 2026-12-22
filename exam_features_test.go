package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"harness-builder/internal/examserver"
	"harness-builder/internal/experiment"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
	"harness-builder/internal/site"
)

func setupRemoteExamEnv(t *testing.T, withoutModel bool, uses int, upstreamURL string) (ownerRoot, devDir, sockPath, tokFile string, store *examserver.Store, stop func()) {
	t.Helper()
	ownerPlan := staticFixture(t)
	ownerRoot = ownerPlan.Project.Root
	t.Setenv("ANTHROPIC_BASE_URL", upstreamURL)
	if withoutModel {
		cfgPath := filepath.Join(ownerRoot, "project.toml")
		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		raw = append(raw, []byte("\n[exam]\nwithout_model = true\nuses = 2\n")...)
		if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ownerRoot, "tickets/holdout/H01.txt"), []byte("Secret WIRE_IN_CANARY_112233\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ownerRoot, "answers/holdout/H01.json"), []byte(`{"queue":"WIRE_LBL_CANARY_445566","priority":"P1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ownerPlan, err := resolveOwnerPlan(ownerRoot, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ownerPlan.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	storeDir := filepath.Join(t.TempDir(), "store")
	t.Cleanup(func() { writableTree(storeDir) })
	store, err = examserver.Init(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := store.AddPack(t.Context(), ownerPlan, "test")
	if err != nil {
		t.Fatal(err)
	}
	g, token, err := store.CreateGrant(examserver.GrantOptions{Pack: meta.ID, Uses: uses, AllowedUIDs: []int{os.Geteuid()}})
	if err != nil {
		t.Fatal(err)
	}
	sockDir, err := os.MkdirTemp("/tmp", "hbxf-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sockPath = filepath.Join(sockDir, "s.sock")
	ctx, cancel := context.WithCancel(context.Background())
	srv := &examserver.Server{Store: store, Resolve: func(root string) (*plan.Plan, error) { return resolveOwnerPlan(root, "") }}
	done := make(chan error, 1)
	go func() { done <- srv.ServeUnix(ctx, sockPath) }()
	for range 50 {
		if _, err := os.Stat(sockPath); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	devDir = filepath.Join(t.TempDir(), "dev")
	t.Cleanup(func() { writableTree(devDir) })
	tokFile = filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(tokFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ownerProj, _, err := staticProject(ownerRoot, "")
	if err != nil {
		t.Fatal(err)
	}
	// Wrap the server socket through a wire-recording proxy to inspect raw bytes.
	proxySock := filepath.Join(sockDir, "p.sock")
	pln, err := net.Listen("unix", proxySock)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	var wireMu sync.Mutex
	var wireBuf bytes.Buffer
	var wg sync.WaitGroup
	go func() {
		for {
			c, err := pln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer c.Close()
				up, err := net.Dial("unix", sockPath)
				if err != nil {
					return
				}
				defer up.Close()
				doneCopy := make(chan struct{}, 2)
				go func() { io.Copy(up, c); doneCopy <- struct{}{} }()
				go func() {
					buf := make([]byte, 4096)
					for {
						n, err := up.Read(buf)
						if n > 0 {
							wireMu.Lock()
							wireBuf.Write(buf[:n])
							wireMu.Unlock()
							c.Write(buf[:n])
						}
						if err != nil {
							break
						}
					}
					doneCopy <- struct{}{}
				}()
				<-doneCopy
			}()
		}
	}()
	if err := store.ExportPublic(ownerProj, examserver.ExportOptions{
		PackID: meta.ID, OutDir: devDir, Backend: "unix:" + proxySock, GrantID: g.ID, TokenFile: tokFile,
	}); err != nil {
		pln.Close()
		cancel()
		t.Fatal(err)
	}
	t.Chdir(devDir)
	if _, err := site.Prepare(devDir, site.Options{Local: true, Apply: true, Model: "offline"}); err != nil {
		pln.Close()
		cancel()
		t.Fatal(err)
	}
	stop = func() {
		pln.Close()
		cancel()
		<-done
		wg.Wait()
		wireMu.Lock()
		raw := wireBuf.Bytes()
		wireMu.Unlock()
		for _, c := range []string{"WIRE_IN_CANARY_112233", "WIRE_LBL_CANARY_445566"} {
			if bytes.Contains(raw, []byte(c)) {
				t.Errorf("canary %q leaked onto raw wire bytes", c)
			}
		}
	}
	return ownerRoot, devDir, proxySock, tokFile, store, stop
}

func TestExamWithoutModelTamperResumeAndClose(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		var body struct {
			System string `json:"system"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		text := "{}"
		if strings.Contains(body.System, "This is the portable file editor.") {
			text = `{"files":{"prompt.txt":"Improved"},"reason":"dev"}`
		}
		_ = json.NewEncoder(w).Encode(plan.Object{
			"model":   "offline",
			"content": []plan.Object{{"type": "text", "text": text}},
			"usage":   plan.Object{"input_tokens": 5, "output_tokens": 3},
		})
	}))
	defer upstream.Close()
	_, devDir, _, _, _, stop := setupRemoteExamEnv(t, true, 2, upstream.URL)
	defer stop()
	t.Setenv("HB_EXAM_SAME_USER_TEST", "1")
	devPlan, err := resolveStatic("")
	if err != nil {
		t.Fatal(err)
	}
	if err := devPlan.Configure("90s", "1m"); err != nil {
		t.Fatal(err)
	}
	if _, err := devPlan.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	s, err := experiment.Open(t.Context(), devPlan, devPlan.ID, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := s.Start(t.Context())
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	out, err := rt.Optimize()
	rt.Stop()
	s.Close()
	if err != nil || out["reached"] != true {
		t.Fatalf("optimize failed: %v %v", out, err)
	}
	// Sitting 1: without_model runs 3 objects x 2 tasks, only 4 model calls!
	before := calls.Load()
	es, err := experiment.OpenForExam(devPlan, "000001")
	if err != nil {
		t.Fatal(err)
	}
	final, err := es.RunExam(t.Context(), nil, false)
	if err != nil {
		es.Close()
		t.Fatal(err)
	}
	pubPath, err := experiment.PublishState(es.State)
	es.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got := calls.Load() - before; got != 4 {
		t.Fatalf("expected 4 model calls (without_model makes 0), got %d", got)
	}
	if res := final["results"].(plan.Object); res["delivered-without-model"].(plan.Object)["counted"] != 2 && res["delivered-without-model"].(plan.Object)["counted"] != json.Number("2") {
		t.Fatalf("missing delivered-without-model: %#v", res)
	}
	// Verify exam-<seq>.json was published alongside report.json.
	matches, _ := filepath.Glob(filepath.Join(pubPath, "exam-*.json"))
	if len(matches) != 1 {
		t.Fatalf("expected 1 exam-<seq>.json in %s, got %v", pubPath, matches)
	}
	// Verify optimize --resume is refused after exam_started.
	if _, err := experiment.Resume(devPlan, "000001"); err == nil || !strings.Contains(err.Error(), "closed after an exam starts") {
		t.Fatalf("expected resume refusal after exam_started, got %v", err)
	}
	// Sitting 2: start a second exam, tamper v1, verify exam_refused and CloseExam.
	es2, err := experiment.OpenForExam(devPlan, "000001")
	if err != nil {
		t.Fatal(err)
	}
	defer es2.Close()
	// Interrupt before completion or verify RunExam refuses changed v1.
	v1Dir := filepath.Join(es2.State, "harness/versions/v1")
	writableTree(v1Dir)
	os.Chmod(filepath.Join(v1Dir, "prompt.txt"), 0o600)
	if err := os.WriteFile(filepath.Join(v1Dir, "prompt.txt"), []byte("TAMPERED"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := es2.RunExam(t.Context(), nil, false); err == nil || !strings.Contains(err.Error(), "EXAM_CHANGED") {
		t.Fatalf("expected EXAM_CHANGED for tampered v1, got %v", err)
	}
	_ = devDir
	_ = ledger.Read
}
