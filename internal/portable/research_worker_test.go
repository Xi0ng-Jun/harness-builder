package portable

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type workerRequest struct {
	System   string `json:"system"`
	Model    string `json:"model"`
	Messages []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
}

func workerWrite(t *testing.T, name, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func workerSetup(t *testing.T) (string, string, string) {
	t.Helper()
	root := t.TempDir()
	workspace := filepath.Join(root, "work")
	tasks := filepath.Join(root, "tasks")
	materials := filepath.Join(root, "materials")
	brief := filepath.Join(root, "brief.md")
	rootBrief := filepath.Join(root, "root.md")
	worker := filepath.Join(root, "workers", "worker-1")
	files := map[string]string{
		filepath.Join(workspace, "harness", "prompt.txt"):   "harness prompt",
		filepath.Join(workspace, "harness", "start"):        "launcher",
		filepath.Join(workspace, "researcher", "GUIDE.md"):  "stale researcher guide",
		filepath.Join(workspace, "research", "progress.md"): "private progress",
		filepath.Join(workspace, "experience", "GUIDE.md"):  "experience note",
		filepath.Join(tasks, "p1", "instruction.md"):        "practice instruction",
		filepath.Join(materials, "0001", "note.txt"):        "material note",
		filepath.Join(root, "private"):                      "not public",
		brief:                                               "Investigate the stale build.\n\nResearch notes (advisory):\nUse reusable capability\n",
		rootBrief:                                           "Fixed rules for delegated workers.\n",
	}
	for name, body := range files {
		workerWrite(t, name, body)
	}
	if err := os.MkdirAll(worker, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(worker)
	t.Setenv("HB_WORKER", filepath.Base(worker))
	t.Setenv("HB_WORKSPACE", workspace)
	t.Setenv("HB_TASKS", tasks)
	t.Setenv("HB_MATERIALS", materials)
	t.Setenv("HB_BRIEF", brief)
	t.Setenv("HB_ROOT_BRIEF", rootBrief)
	return worker, brief, rootBrief
}

func workerModel(t *testing.T, reply string, calls *int, seen *workerRequest) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		if r.URL.Path != "/v1/messages" || r.Header.Get("X-Api-Key") != "local" {
			t.Errorf("unexpected request: %s %q", r.URL.Path, r.Header.Get("X-Api-Key"))
		}
		if err := json.NewDecoder(r.Body).Decode(seen); err != nil {
			t.Errorf("decode model request: %v", err)
		}
		if err := json.NewEncoder(w).Encode(object{"content": []object{{"type": "text", "text": reply}}}); err != nil {
			t.Errorf("write model response: %v", err)
		}
	}))
}

func workerModelEnv(t *testing.T, server *httptest.Server) {
	t.Helper()
	t.Setenv("HB_MODEL_URL", server.URL)
	t.Setenv("HB_MODEL_KEY", "local")
	t.Setenv("HB_MODEL", "m")
}

func TestResearchWorker(t *testing.T) {
	worker, _, _ := workerSetup(t)
	var calls int
	var seen workerRequest
	answer := "plain answer\nwith details"
	server := workerModel(t, answer, &calls, &seen)
	defer server.Close()
	workerModelEnv(t, server)
	if err := ResearchWorker(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("expected one model request", calls)
	}
	if !strings.HasPrefix(seen.System, "You are a delegated developer.") {
		t.Fatalf("unexpected system prefix: %q", seen.System)
	}
	for _, want := range []string{"Fixed rules for delegated workers.", "Investigate the stale build.", "Use reusable capability"} {
		if !strings.Contains(seen.System, want) {
			t.Fatalf("system missing %q: %s", want, seen.System)
		}
	}
	if strings.Count(seen.System, "Use reusable capability") != 1 {
		t.Fatal("guide duplicated", seen.System)
	}
	for _, forbidden := range []string{"stale researcher guide", "private progress", "experience note", "not public"} {
		if strings.Contains(seen.System, forbidden) {
			t.Fatal("read unrelated workspace text", forbidden)
		}
	}
	if seen.Model != "m" || len(seen.Messages) != 1 || seen.Messages[0].Role != "user" {
		t.Fatalf("unexpected model request: %+v", seen)
	}
	var context map[string]map[string]string
	if err := json.Unmarshal([]byte(seen.Messages[0].Content), &context); err != nil {
		t.Fatal(err)
	}
	if context["tasks"]["p1/instruction.md"] != "practice instruction" ||
		context["materials"]["0001/note.txt"] != "material note" ||
		context["harness"]["prompt.txt"] != "harness prompt" ||
		context["harness"]["start"] != "launcher" {
		t.Fatalf("unexpected context: %+v", context)
	}
	for _, forbidden := range []string{"stale researcher guide", "private progress", "experience note", "not public"} {
		if strings.Contains(seen.Messages[0].Content, forbidden) {
			t.Fatal("read unrelated workspace text into context", forbidden)
		}
	}
	raw, err := os.ReadFile(filepath.Join(worker, "result.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != answer {
		t.Fatalf("unexpected result: %q", string(raw))
	}
	entries, err := os.ReadDir(worker)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "result.md" {
		t.Fatalf("unexpected worker files: %v", entries)
	}
}

func TestResearchWorkerWithoutGuide(t *testing.T) {
	_, brief, _ := workerSetup(t)
	if err := os.WriteFile(brief, []byte("Only the assignment.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var calls int
	var seen workerRequest
	server := workerModel(t, "done", &calls, &seen)
	defer server.Close()
	workerModelEnv(t, server)
	if err := ResearchWorker(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !strings.HasPrefix(seen.System, "You are a delegated developer.") ||
		!strings.Contains(seen.System, "Only the assignment.") ||
		strings.Contains(seen.System, "Research notes") {
		t.Fatal(seen.System)
	}
	if raw, err := os.ReadFile("result.md"); err != nil || string(raw) != "done" {
		t.Fatal(string(raw), err)
	}
}

func TestResearchWorkerRejectsWrongDirectory(t *testing.T) {
	for _, worker := range []string{"", "other-worker"} {
		t.Run(fmt.Sprintf("worker=%q", worker), func(t *testing.T) {
			workerSetup(t)
			t.Setenv("HB_WORKER", worker)
			var calls int
			var seen workerRequest
			server := workerModel(t, "unused", &calls, &seen)
			defer server.Close()
			workerModelEnv(t, server)
			if err := ResearchWorker(); err == nil {
				t.Fatal("accepted mismatched worker directory")
			}
			if calls != 0 {
				t.Fatal("called model for mismatched worker")
			}
			if _, err := os.Lstat("result.md"); !os.IsNotExist(err) {
				t.Fatal("wrote result for mismatched worker")
			}
		})
	}
}

func TestResearchWorkerRequiresEnvironment(t *testing.T) {
	for _, key := range []string{"HB_BRIEF", "HB_ROOT_BRIEF", "HB_TASKS", "HB_MATERIALS", "HB_WORKSPACE"} {
		t.Run(key, func(t *testing.T) {
			workerSetup(t)
			t.Setenv(key, "")
			var calls int
			var seen workerRequest
			server := workerModel(t, "unused", &calls, &seen)
			defer server.Close()
			workerModelEnv(t, server)
			if err := ResearchWorker(); err == nil {
				t.Fatal("accepted missing environment")
			}
			if calls != 0 {
				t.Fatal("called model without environment")
			}
			if _, err := os.Lstat("result.md"); !os.IsNotExist(err) {
				t.Fatal("wrote result without environment")
			}
		})
	}
}

func TestResearchWorkerKeepsExistingResult(t *testing.T) {
	worker, _, _ := workerSetup(t)
	existing := filepath.Join(worker, "result.md")
	if err := os.WriteFile(existing, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	var calls int
	var seen workerRequest
	server := workerModel(t, "replacement", &calls, &seen)
	defer server.Close()
	workerModelEnv(t, server)
	if err := ResearchWorker(); err == nil {
		t.Fatal("replaced existing result")
	}
	if calls != 1 {
		t.Fatal("expected one model request", calls)
	}
	if raw, err := os.ReadFile(existing); err != nil || string(raw) != "existing" {
		t.Fatal(string(raw), err)
	}
}

func TestResearchWorkerModelErrorWritesNothing(t *testing.T) {
	workerSetup(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "failure", http.StatusInternalServerError)
	}))
	defer server.Close()
	workerModelEnv(t, server)
	if err := ResearchWorker(); err == nil {
		t.Fatal("accepted model error")
	}
	if _, err := os.Lstat("result.md"); !os.IsNotExist(err) {
		t.Fatal("wrote result after model error")
	}
}
