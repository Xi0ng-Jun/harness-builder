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

func file(t *testing.T, name, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	for key, dir := range map[string]string{"HB_WORKSPACE": "work", "HB_TASKS": "tasks", "HB_MATERIALS": "materials", "HB_BRIEF": "brief", "HB_HARNESS": "work/harness"} {
		t.Setenv(key, dir)
	}
	file(t, "work/harness/prompt.txt", "old")
	file(t, "work/harness/start", "launcher")
	file(t, "work/harness/MANIFEST.md", "note")
	file(t, "tasks/p1/instruction.md", "practice")
	file(t, "materials/input", "data")
	file(t, "brief", "original brief")
	file(t, "private", "not public")
	if err := os.Symlink("../../private", "work/harness/link"); err != nil {
		t.Fatal(err)
	}
}

func TestDeveloper(t *testing.T) {
	setup(t)
	var operations []string
	call := func(op string, args object) (object, error) {
		operations = append(operations, op)
		if op == "run" && (len(args) != 2 || args["task"] != "p1" || args["harness"] != "harness") {
			t.Fatal(args)
		}
		return object{"score_output": object{"score.json": "0.5"}, "record": object{"invalid": "valid"}}, nil
	}
	n := 0
	ask := func(system, input string) (string, error) {
		n++
		if !strings.HasPrefix(system, "original brief\n") || strings.Contains(input, "not public") || strings.Contains(input, "launcher") {
			t.Fatal(system, input)
		}
		if n == 1 {
			return `{"files":{"prompt.txt":"candidate"},"reason":"first","test":"p1"}`, nil
		}
		if !strings.Contains(input, "candidate") || !strings.Contains(input, "0.5") || !strings.Contains(input, "valid") {
			t.Fatal(input)
		}
		return `{"files":{},"reason":"reviewed"}`, nil
	}
	if err := develop(ask, call); err != nil {
		t.Fatal(err)
	}
	manifest, _ := os.ReadFile("work/harness/MANIFEST.md")
	if string(manifest) != "reviewed\n" || strings.Join(operations, ",") != "status,run,deliver" {
		t.Fatal(operations, string(manifest))
	}
}

func TestRejectEdits(t *testing.T) {
	for _, reply := range []string{
		`{"files":{"../other":"x"},"reason":"why"}`,
		`{"files":{"link":"x"},"reason":"why"}`,
		`{"files":{"plugins/new.py":"x"},"reason":"why"}`,
		`{"files":{"start":"x"},"reason":"why"}`,
		`{"files":{"prompt.txt":null},"reason":"why"}`,
		`{"files":{},"reason":" "}`,
		`{"files":{},"reason":"why","test":"H01"}`,
	} {
		t.Run(reply, func(t *testing.T) {
			setup(t)
			err := develop(func(string, string) (string, error) { return reply, nil }, func(op string, args object) (object, error) {
				if op != "status" {
					t.Fatal(op)
				}
				return object{}, nil
			})
			if err == nil {
				t.Fatal("accepted invalid edit")
			}
			if b, _ := os.ReadFile("private"); string(b) != "not public" {
				t.Fatal("modified private file")
			}
		})
	}
}

func TestSolver(t *testing.T) {
	setup(t)
	file(t, "input.txt", "user")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data object
		if json.NewDecoder(r.Body).Decode(&data) != nil || data["system"] != "old\n\ninstruction" || data["model"] != "m" || r.Header.Get("x-api-key") != "local" || r.URL.Path != "/v1/messages" {
			t.Error(data)
		}
		fmt.Fprint(w, `{"content":[{"type":"text","text":"one"},{"type":"thinking"},{"type":"text","text":"two"}]}`)
	}))
	defer s.Close()
	t.Setenv("HB_MODEL_URL", s.URL)
	t.Setenv("HB_MODEL_KEY", "local")
	t.Setenv("HB_MODEL", "m")
	t.Setenv("HB_ARTIFACT", "result.json")
	if err := Solve("prompt.txt", strings.NewReader("instruction")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile("result.json"); string(b) != "onetwo" {
		t.Fatal(string(b))
	}
}

func TestWorkerCannotNominateSwitchShareOrFallback(t *testing.T) {
	cases := map[string]string{
		"deliver":  `{"op":"deliver","args":{"version":"v0"}}`,
		"use":      `{"op":"researcher","args":{"action":"use","version":"r1"}}`,
		"share":    `{"files":{},"reason":"why","share":{"note":"n","scope":"s","recheck":"r"}}`,
		"fallback": `{"files":{},"reason":"why","test":"p1","fallback":"v0"}`,
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			setup(t)
			t.Setenv("HB_WORKER", "worker-1")
			err := develop(func(string, string) (string, error) { return reply, nil }, func(op string, args object) (object, error) {
				if op != "status" {
					t.Fatalf("worker invoked %s", op)
				}
				return object{"fallback": object{}, "method": "research-v2"}, nil
			})
			if err == nil || !strings.Contains(err.Error(), "Leave researcher selection") {
				t.Fatalf("expected worker refusal, got %v", err)
			}
		})
	}
}

func TestPortableRecoversFromRefusedQueryOperation(t *testing.T) {
	setup(t)
	var ops []string
	call := func(op string, args object) (object, error) {
		ops = append(ops, op)
		switch op {
		case "status":
			return object{"fallback": object{}, "method": "research-v2"}, nil
		case "worker":
			return nil, &opError{op: "worker", detail: "expected 1..16 assignments"}
		case "deliver":
			return object{}, nil
		default:
			t.Fatalf("unexpected op %s", op)
			return nil, nil
		}
	}
	turn := 0
	ask := func(_ string, input string) (string, error) {
		turn++
		if turn == 1 {
			return `{"op":"worker","args":{"jobs":[]}}`, nil
		}
		if !strings.Contains(input, `"ok":false`) || !strings.Contains(input, "expected 1..16 assignments") {
			t.Fatalf("expected error observation in turn 2 input, got: %s", input)
		}
		return `{"files":{"prompt.txt":"fixed"},"reason":"recovered"}`, nil
	}
	if err := develop(ask, call); err != nil {
		t.Fatalf("expected recovery after op refusal, got %v", err)
	}
	if strings.Join(ops, ",") != "status,worker,deliver" {
		t.Fatalf("unexpected op sequence: %v", ops)
	}
}
