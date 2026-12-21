package baseline

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"harness-builder/internal/identity"
)

func writeFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func writeJSON(t *testing.T, path string, value any) {
	t.Helper()
	raw, err := identity.Canonical(value)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, string(raw), 0600)
}

func baseRecord(task, rid string) Object {
	return Object{
		"area": "dev", "pool": "baseline", "version": "v0", "run": rid, "task": task,
		"model_allowed": true, "harness_hash": "harness-hash", "run_seconds": json.Number("60"),
		"solver_settings": Object{"thinking": "high"}, "invalid": Object{"verdict": "valid"},
		"usage":        Object{"response_models": []any{"model-x"}},
		"run_result":   Object{"exit_code": 0, "timed_out": false},
		"score_result": Object{"exit_code": 0, "timed_out": false}, "score": json.Number("0.25"),
	}
}

func fixture(t *testing.T) (string, string, Spec, Object) {
	t.Helper()
	folder := filepath.Join(t.TempDir(), "baseline")
	runs := Object{"p1": "r0001", "p2": "r0002"}
	for task, rid := range runs {
		dir := filepath.Join(folder, rid.(string))
		writeJSON(t, filepath.Join(dir, "record.json"), baseRecord(task, rid.(string)))
		writeJSON(t, filepath.Join(dir, "score", "score.json"), Object{"score": json.Number("0.25")})
		writeFile(t, filepath.Join(dir, "trace"), "trace", 0600)
	}
	manifest := Object{"contract": "contract-digest", "source": "test", "runs": runs}
	writeJSON(t, filepath.Join(folder, "manifest.json"), manifest)
	expected, err := identity.ArchiveTree(folder)
	if err != nil {
		t.Fatal(err)
	}
	spec := Spec{Contract: "contract-digest", Harness: "harness-hash", ScoreFile: "score.json", ScoreKey: "score",
		Practice: []string{"p1", "p2"}, Settings: Object{"thinking": "high"}, Seconds: json.Number("60")}
	return folder, expected, spec, manifest
}

func rehash(t *testing.T, folder string) string {
	t.Helper()
	hash, err := identity.ArchiveTree(folder)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func mutateRecord(t *testing.T, folder, rid string, change func(Object)) {
	t.Helper()
	path := filepath.Join(folder, rid, "record.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	value, err := identity.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	row := value.(Object)
	change(row)
	writeJSON(t, path, row)
}

func TestInspectSuccessAndArchiveCoverage(t *testing.T) {
	folder, expected, spec, manifest := fixture(t)
	info, err := Inspect(folder, expected, spec)
	if err != nil {
		t.Fatal(err)
	}
	if info["sha256"] != expected || info["source"] != "test" || !reflect.DeepEqual(info["runs"], manifest["runs"]) ||
		!reflect.DeepEqual(info["response_models"], []any{"model-x"}) {
		t.Fatalf("unexpected info: %#v", info)
	}
	writeFile(t, filepath.Join(folder, "__pycache__", "x.pyc"), "cache", 0600)
	if _, err = Inspect(folder, expected, spec); !errors.Is(err, errArchive) {
		t.Fatalf("wanted archive drift after __pycache__, got %v", err)
	}
	if _, err = Inspect(folder, rehash(t, folder), spec); err != nil {
		t.Fatal("archive with __pycache__ should be accepted with its hash:", err)
	}
}

func TestInspectRecordChecks(t *testing.T) {
	cases := []struct {
		name   string
		change func(Object)
		want   error
	}{
		{"area", func(r Object) { r["area"] = "exam" }, nil},
		{"pool", func(r Object) { r["pool"] = "dev" }, nil},
		{"version", func(r Object) { r["version"] = "v1" }, nil},
		{"run", func(r Object) { r["run"] = "r9999" }, nil},
		{"task", func(r Object) { r["task"] = "p2" }, nil},
		{"harness", func(r Object) { r["harness_hash"] = "other" }, nil},
		{"model allowed number", func(r Object) { r["model_allowed"] = json.Number("1") }, nil},
		{"verdict", func(r Object) { r["invalid"] = Object{"verdict": "invalid"} }, nil},
		{"settings", func(r Object) { r["solver_settings"] = Object{"thinking": "low"} }, nil},
		{"seconds", func(r Object) { r["run_seconds"] = json.Number("61") }, nil},
		{"exit", func(r Object) { r["score_result"] = Object{"exit_code": 1, "timed_out": false} }, nil},
		{"timeout", func(r Object) { r["score_result"] = Object{"exit_code": 0, "timed_out": true} }, nil},
		{"score type", func(r Object) { r["score"] = "0.25" }, nil},
		{"score bool", func(r Object) { r["score"] = true }, nil},
		{"score value", func(r Object) { r["score"] = json.Number("0.5") }, nil},
		{"model empty", func(r Object) { r["usage"] = Object{"response_models": []any{""}} }, errModel},
		{"model many", func(r Object) { r["usage"] = Object{"response_models": []any{"a", "b"}} }, errModel},
		{"model wrong type", func(r Object) { r["usage"] = Object{"response_models": []any{json.Number("1")}} }, errModel},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			folder, _, spec, _ := fixture(t)
			mutateRecord(t, folder, "r0001", tc.change)
			_, err := Inspect(folder, rehash(t, folder), spec)
			if err == nil {
				t.Fatal("accepted invalid record")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if tc.want == nil && !strings.Contains(err.Error(), "Incompatible baseline record") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestInspectStructureModelsAndPractice(t *testing.T) {
	t.Run("contract", func(t *testing.T) {
		folder, expected, spec, _ := fixture(t)
		spec.Contract = "other"
		if _, err := Inspect(folder, expected, spec); !errors.Is(err, errContract) {
			t.Fatal(err)
		}
	})
	t.Run("practice set", func(t *testing.T) {
		folder, expected, spec, _ := fixture(t)
		spec.Practice = []string{"p1"}
		if _, err := Inspect(folder, expected, spec); !errors.Is(err, errRuns) {
			t.Fatal(err)
		}
	})
	t.Run("duplicate runs", func(t *testing.T) {
		folder, _, spec, _ := fixture(t)
		writeJSON(t, filepath.Join(folder, "manifest.json"), Object{"contract": "contract-digest", "source": "test", "runs": Object{"p1": "r0001", "p2": "r0001"}})
		if _, err := Inspect(folder, rehash(t, folder), spec); !errors.Is(err, errRuns) {
			t.Fatal(err)
		}
	})
	t.Run("run id", func(t *testing.T) {
		folder, _, spec, _ := fixture(t)
		writeJSON(t, filepath.Join(folder, "manifest.json"), Object{"contract": "contract-digest", "source": "test", "runs": Object{"p1": "r0001", "p2": "../x"}})
		if _, err := Inspect(folder, rehash(t, folder), spec); !errors.Is(err, errRunID) {
			t.Fatal(err)
		}
	})
	t.Run("inconsistent models", func(t *testing.T) {
		folder, _, spec, _ := fixture(t)
		mutateRecord(t, folder, "r0002", func(r Object) { r["usage"] = Object{"response_models": []any{"other"}} })
		if _, err := Inspect(folder, rehash(t, folder), spec); !errors.Is(err, errModel) {
			t.Fatal(err)
		}
	})
	t.Run("invalid archive", func(t *testing.T) {
		folder, expected, spec, _ := fixture(t)
		if _, err := Inspect(folder, "", spec); !errors.Is(err, errArchive) {
			t.Fatal(err)
		}
		if _, err := Inspect(folder, strings.Repeat("0", 64), spec); !errors.Is(err, errArchive) {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(folder, "r0001", "trace"), "changed", 0600)
		if _, err := Inspect(folder, expected, spec); !errors.Is(err, errArchive) {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(folder, "r0001", "record.json"), "{", 0600)
		if _, err := Inspect(folder, rehash(t, folder), spec); !errors.Is(err, errInvalid) {
			t.Fatal(err)
		}
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(folder, link); err != nil {
			t.Fatal(err)
		}
		if _, err := Inspect(link, expected, spec); !errors.Is(err, errArchive) {
			t.Fatal(err)
		}
	})
	t.Run("archive link", func(t *testing.T) {
		folder, expected, spec, _ := fixture(t)
		if err := os.Symlink("trace", filepath.Join(folder, "r0001", "link")); err != nil {
			t.Fatal(err)
		}
		if _, err := Inspect(folder, expected, spec); !errors.Is(err, errArchive) {
			t.Fatal(err)
		}
	})
}

func TestInspectScores(t *testing.T) {
	t.Run("score file missing", func(t *testing.T) {
		folder, _, spec, _ := fixture(t)
		if err := os.Remove(filepath.Join(folder, "r0001", "score", "score.json")); err != nil {
			t.Fatal(err)
		}
		_, err := Inspect(folder, rehash(t, folder), spec)
		if err == nil || !strings.Contains(err.Error(), "Incompatible baseline record for p1") && !strings.Contains(err.Error(), "Incompatible baseline record for p2") {
			t.Fatal(err)
		}
	})
	t.Run("unsafe score path", func(t *testing.T) {
		folder, expected, spec, _ := fixture(t)
		writeFile(t, filepath.Join(folder, "r0001", "score", "escape.json"), `{"score":0.25}`, 0600)
		spec.ScoreFile = "../r0001/score/escape.json"
		if _, err := Inspect(folder, expected, spec); err == nil {
			t.Fatal("accepted traversal score file")
		}
	})
	t.Run("dotted key", func(t *testing.T) {
		folder, _, spec, _ := fixture(t)
		for _, rid := range []string{"r0001", "r0002"} {
			writeJSON(t, filepath.Join(folder, rid, "score", "score.json"), Object{"result": Object{"value": json.Number("0.25")}})
		}
		spec.ScoreKey = "result.value"
		if _, err := Inspect(folder, rehash(t, folder), spec); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("raw number and bool", func(t *testing.T) {
		folder, _, spec, _ := fixture(t)
		for _, rid := range []string{"r0001", "r0002"} {
			writeFile(t, filepath.Join(folder, rid, "score", "score.txt"), " 0.25\n", 0600)
		}
		spec.ScoreFile, spec.ScoreKey = "score.txt", ""
		if _, err := Inspect(folder, rehash(t, folder), spec); err != nil {
			t.Fatal(err)
		}
		for _, rid := range []string{"r0001", "r0002"} {
			writeJSON(t, filepath.Join(folder, rid, "score", "score.json"), Object{"score": true})
			mutateRecord(t, folder, rid, func(r Object) { r["score"] = json.Number("1") })
		}
		spec.ScoreFile, spec.ScoreKey = "score.json", "score"
		if _, err := Inspect(folder, rehash(t, folder), spec); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("exact large integer", func(t *testing.T) {
		folder, _, spec, _ := fixture(t)
		for _, rid := range []string{"r0001", "r0002"} {
			writeJSON(t, filepath.Join(folder, rid, "score", "score.json"), Object{"score": json.Number("9007199254740993")})
			mutateRecord(t, folder, rid, func(r Object) { r["score"] = json.Number("9007199254740993") })
		}
		_, err := Inspect(folder, rehash(t, folder), spec)
		if err == nil || !strings.Contains(err.Error(), "Incompatible baseline record") {
			t.Fatalf("rounded score accepted: %v", err)
		}
		for _, rid := range []string{"r0001", "r0002"} {
			writeJSON(t, filepath.Join(folder, rid, "score", "score.json"), Object{"score": json.Number("9007199254740992")})
			mutateRecord(t, folder, rid, func(r Object) { r["score"] = json.Number("9007199254740992") })
		}
		if _, err := Inspect(folder, rehash(t, folder), spec); err != nil {
			t.Fatal(err)
		}
	})
}

func TestContractSelection(t *testing.T) {
	scene := t.TempDir()
	writeFile(t, filepath.Join(scene, "scenario.json"), "ignored", 0600)
	writeFile(t, filepath.Join(scene, "evaluation.toml"), "ignored", 0600)
	writeFile(t, filepath.Join(scene, "private", "secret"), "ignored", 0600)
	writeFile(t, filepath.Join(scene, "__pycache__", "x.pyc"), "ignored", 0600)
	writeFile(t, filepath.Join(scene, "run.py"), "print(1)\n", 0600)
	writeFile(t, filepath.Join(scene, "harness", "start"), "#!/bin/sh\n", 0700)
	writeFile(t, filepath.Join(scene, "harness", "__pycache__", "x.pyc"), "ignored", 0600)
	writeFile(t, filepath.Join(scene, "tasks", "p1", "task.json"), "{}\n", 0600)
	cfg := Object{
		"tasks": []any{Object{"id": "p1"}}, "commands": Object{"run": []any{"python3"}},
		"score": Object{"file": "score.json", "key": "score"}, "split": Object{"practice": []any{"p1"}, "exam": []any{}},
		"exam": Object{"compare": Object{"base": "harness"}}, "initial_harness": "harness",
		"models":          Object{"solver": "s", "developer": "d", "developer_upstream_url": "x", "upstream_url": "u", "upstream_key_env": "K"},
		"solver_settings": Object{"thinking": "high"},
		"limits":          Object{"run_seconds": json.Number("60"), "score_seconds": json.Number("30"), "run_budget": Object{"requests": json.Number("5")}, "dev_seconds": json.Number("99")},
		"developer":       Object{"command": []any{"x"}},
	}
	harnessHash, err := identity.Tree(filepath.Join(scene, "harness"))
	if err != nil {
		t.Fatal(err)
	}
	tasksHash, err := identity.Tree(filepath.Join(scene, "tasks"))
	if err != nil {
		t.Fatal(err)
	}
	runHash, err := identity.File(filepath.Join(scene, "run.py"))
	if err != nil {
		t.Fatal(err)
	}
	expected, err := identity.Digest(Object{
		"files":    Object{"harness": harnessHash, "run.py": runHash, "tasks": tasksHash},
		"config":   Object{"tasks": cfg["tasks"], "commands": cfg["commands"], "score": cfg["score"], "split": cfg["split"], "exam": cfg["exam"], "initial_harness": "harness"},
		"models":   Object{"solver": "s", "upstream_url": "u", "upstream_key_env": "K"},
		"settings": cfg["solver_settings"],
		"limits":   Object{"run_seconds": json.Number("60"), "run_budget": Object{"requests": json.Number("5")}, "score_seconds": json.Number("30")},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Contract(scene, cfg)
	if err != nil || got != expected {
		t.Fatalf("got %s want %s: %v", got, expected, err)
	}
	writeFile(t, filepath.Join(scene, "notes.txt"), "new\n", 0600)
	if err := os.Symlink("notes.txt", filepath.Join(scene, "linked.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err = Contract(scene, cfg); err == nil {
		t.Fatal("accepted symlink scene entry")
	}
	delete(cfg, "solver_settings")
	cfg["models"] = Object{"solver": "s", "developer": "d", "developer_upstream_url": "x", "upstream_url": "u", "upstream_key_env": "K"}
	if err := os.Remove(filepath.Join(scene, "linked.txt")); err != nil {
		t.Fatal(err)
	}
	got, err = Contract(scene, cfg)
	want, _ := identity.Digest(Object{
		"files":  Object{"harness": harnessHash, "run.py": runHash, "tasks": tasksHash, "notes.txt": func() string { h, _ := identity.File(filepath.Join(scene, "notes.txt")); return h }()},
		"config": Object{"tasks": cfg["tasks"], "commands": cfg["commands"], "score": cfg["score"], "split": cfg["split"], "exam": cfg["exam"], "initial_harness": "harness"},
		"models": Object{"solver": "s", "upstream_url": "u", "upstream_key_env": "K"}, "settings": Object{},
		"limits": Object{"run_seconds": json.Number("60"), "run_budget": Object{"requests": json.Number("5")}, "score_seconds": json.Number("30")},
	})
	if err != nil || got != want {
		t.Fatalf("default settings: got %s want %s: %v", got, want, err)
	}
}

func TestArchiveEncodingIncludesPycache(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "__pycache__", "x"), "c", 0600)
	writeFile(t, filepath.Join(root, "a", "b"), "b", 0700)
	writeFile(t, filepath.Join(root, "a.txt"), "t", 0600)
	writeFile(t, filepath.Join(root, "z"), "z", 0600)
	lines := fmt.Sprintf("[\"d\", \"__pycache__\"]\n[\"f\", \"__pycache__/x\", false, \"%x\"]\n[\"d\", \"a\"]\n[\"f\", \"a/b\", true, \"%x\"]\n[\"f\", \"a.txt\", false, \"%x\"]\n[\"f\", \"z\", false, \"%x\"]\n",
		sha256.Sum256([]byte("c")), sha256.Sum256([]byte("b")), sha256.Sum256([]byte("t")), sha256.Sum256([]byte("z")))
	want := fmt.Sprintf("%x", sha256.Sum256([]byte(lines)))
	got, err := identity.ArchiveTree(root)
	if err != nil || got != want {
		t.Fatalf("got %q want %q: %v", got, want, err)
	}
}
