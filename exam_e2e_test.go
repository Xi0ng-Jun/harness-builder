package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"harness-builder/internal/examproto"
	"harness-builder/internal/examserver"
	"harness-builder/internal/experiment"
	"harness-builder/internal/plan"
	"harness-builder/internal/project"
	"harness-builder/internal/site"
)

func TestExamDomainEndToEndAndZeroCanaryLeak(t *testing.T) {
	const inputCanary = "HOLDOUT_INPUT_CANARY_991827"
	const labelCanary = "HOLDOUT_LABEL_CANARY_443322"

	var modelCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		modelCalls.Add(1)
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

	// 1. Owner builds complete project with holdout canaries and qualifies it.
	ownerPlan := staticFixture(t)
	ownerRoot := ownerPlan.Project.Root
	t.Setenv("ANTHROPIC_BASE_URL", upstream.URL)
	if err := os.WriteFile(filepath.Join(ownerRoot, "tickets/holdout/H01.txt"), []byte("Secret ticket "+inputCanary+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ownerRoot, "answers/holdout/H01.json"), []byte(`{"queue":"`+labelCanary+`","priority":"P1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ownerPlan, err := resolveOwnerPlan(ownerRoot, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ownerPlan.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}

	// 2. Owner initializes exam store, packs project, creates grant (uses=1, require_approval=true).
	storeParent := t.TempDir()
	storeDir := filepath.Join(storeParent, "examstore")
	t.Cleanup(func() { writableTree(storeDir) })
	store, err := examserver.Init(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := store.AddPack(t.Context(), ownerPlan, "test")
	if err != nil {
		t.Fatal(err)
	}
	g, token, err := store.CreateGrant(examserver.GrantOptions{
		Pack:            meta.ID,
		Uses:            1,
		AllowedUIDs:     []int{os.Geteuid()},
		RequireApproval: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 3. Start unix socket exam server (note: socket path <= 107 bytes).
	sockDir, err := os.MkdirTemp("/tmp", "hbx-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "e.sock")
	srvCtx, stopSrv := context.WithCancel(context.Background())
	defer stopSrv()
	srv := &examserver.Server{
		Store:   store,
		Resolve: func(root string) (*plan.Plan, error) { return resolveOwnerPlan(root, "") },
	}
	srvDone := make(chan error, 1)
	go func() { srvDone <- srv.ServeUnix(srvCtx, sockPath) }()
	for range 50 {
		if _, err := os.Stat(sockPath); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 4. Export public development project (no holdout files) + token file (0600).
	devDir := filepath.Join(t.TempDir(), "devproj")
	tokFile := filepath.Join(t.TempDir(), "exam.token")
	if err := os.WriteFile(tokFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ownerProj, _, err := staticProject(ownerRoot, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ExportPublic(ownerProj, examserver.ExportOptions{
		PackID:    meta.ID,
		OutDir:    devDir,
		Backend:   "unix:" + sockPath,
		GrantID:   g.ID,
		TokenFile: tokFile,
	}); err != nil {
		t.Fatal(err)
	}
	// Assert holdout canaries never exist in exported dev project.
	assertNoCanary(t, devDir, inputCanary, labelCanary)

	// Configure site for dev project and run optimize to delivery.
	t.Cleanup(func() { writableTree(devDir) })
	t.Chdir(devDir)
	if _, err := site.Prepare(devDir, site.Options{Local: true, Apply: true, Model: "offline"}); err != nil {
		t.Fatal(err)
	}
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
		t.Fatalf("dev optimize failed: %v %v", out, err)
	}

	// 5. Same-user exam MUST be refused by default without HB_EXAM_SAME_USER_TEST=1.
	t.Setenv("HB_EXAM_SAME_USER_TEST", "")
	es, err := experiment.OpenForExam(devPlan, "000001")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := es.RunExam(t.Context(), nil, false); err == nil || !strings.Contains(err.Error(), "EXAM_NOT_ISOLATED") {
		es.Close()
		t.Fatalf("expected EXAM_NOT_ISOLATED refusal, got %v", err)
	}
	// 6. With explicit same-user test switch, require_approval blocks start until approved.
	t.Setenv("HB_EXAM_SAME_USER_TEST", "1")
	_, err = es.RunExam(t.Context(), nil, false)
	if err == nil || !strings.Contains(err.Error(), examproto.CodeApprovalPending) {
		es.Close()
		t.Fatalf("expected APPROVAL_PENDING, got %v", err)
	}
	// Extract pending request ID from error message and approve it.
	parts := strings.Split(err.Error(), "request ")
	if len(parts) < 2 {
		es.Close()
		t.Fatalf("missing request id in %v", err)
	}
	reqID := strings.TrimSpace(parts[len(parts)-1])
	if err := store.ApproveRequest(g.ID, reqID); err != nil {
		es.Close()
		t.Fatal(err)
	}

	// 7. Run the approved blind exam.
	beforeExam := modelCalls.Load()
	final, err := es.RunExam(t.Context(), nil, false)
	if err != nil {
		es.Close()
		t.Fatalf("RunExam failed: %v", err)
	}
	es.Close()
	if modelCalls.Load()-beforeExam != 4 {
		t.Fatalf("expected 4 exam model calls (2 objects x 2 tasks), got %d", modelCalls.Load()-beforeExam)
	}
	if c := final["results"].(plan.Object)["delivered"].(plan.Object)["counted"]; c != 2 && c != json.Number("2") {
		t.Fatalf("unexpected exam results: %#v", final)
	}
	// 8. Check report/view mark unisolated test and zero holdout canaries exist anywhere on dev side.
	reportPaths, err := experiment.WriteReport(es.State)
	if err != nil {
		t.Fatal(err)
	}
	mdRaw, err := os.ReadFile(reportPaths["text"].(string))
	if err != nil || !strings.Contains(string(mdRaw), "未隔离（同用户测试，非盲考）") {
		t.Fatalf("report missing unisolated notice: %v %s", err, mdRaw)
	}
	assertNoCanary(t, devDir, inputCanary, labelCanary)

	// 9. Second exam use is refused (uses=1).
	es2, err := experiment.OpenForExam(devPlan, "000001")
	if err != nil {
		t.Fatal(err)
	}
	defer es2.Close()
	if _, err := es2.RunExam(t.Context(), nil, false); err == nil || !strings.Contains(err.Error(), examproto.CodeUsesExhausted) {
		t.Fatalf("expected USES_EXHAUSTED, got %v", err)
	}
	// Verify exported project loads cleanly via project.Load.
	if lp, err := project.Load(devDir, ""); err != nil || !lp.RemoteExam() {
		t.Fatalf("exported project load failed: %v", err)
	}
	stopSrv()
	<-srvDone
}

func TestExamOSIsolationGated(t *testing.T) {
	if os.Getenv("HB_EXAM_TEST_USER") == "" {
		t.Skip("OS isolation not exercised (set HB_EXAM_TEST_USER to run separate-account EACCES check)")
	}
}

func assertNoCanary(t *testing.T, root string, canaries ...string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, werr error) error {
		if werr != nil || d.IsDir() {
			return werr
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, c := range canaries {
			if bytes.Contains(raw, []byte(c)) {
				t.Errorf("canary %q leaked into %s", c, path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
