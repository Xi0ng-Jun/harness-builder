package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func file(t *testing.T, path, text string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0700))
	must(t, os.WriteFile(path, []byte(text), 0700))
}

func TestScoreContract(t *testing.T) {
	for _, s := range []struct{ raw, field, want string }{
		{`{"score":-0.3}`, "", "-0.3"}, {`1.25e-3`, "$", "1.25e-3"},
		{`{"metric":3,"details":[{"score":1}]}`, "metric", "3"},
		{`{"score":true}`, "", ""}, {`{"score":"0"}`, "", ""}, {`{"Score":1}`, "", ""},
		{`{"score":1,"extra":0}`, "", ""}, {`{"score":0,"sc\u006fre":1}`, "score", ""},
		{`{"metric":0,"x":[{"y":null,"y":0}]}`, "metric", ""},
		{`{"score":0} {}`, "", ""}, {`{"score":1e999}`, "", ""}, {`NaN`, "$", ""},
		{`[2]`, "$", ""}, {`null`, "$", ""}, {`{"score":2}`, "$", ""}, {`0`, "", ""},
	} {
		n, err := parseScore([]byte(s.raw), s.field)
		if n.String() != s.want || (err == nil) != (s.want != "") {
			t.Errorf("%s [%s]: got %q, %v", s.raw, s.field, n, err)
		}
	}
}

func TestCollect(t *testing.T) {
	for _, kind := range []string{"missing", "regular", "directory", "fifo", "hardlink", "symlink", "link-parent", "link-root"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			target := t.TempDir()
			dst := filepath.Join(target, "copy")
			original := filepath.Join(target, "original")
			file(t, original, "private")
			work := filepath.Join(root, "work")
			src := filepath.Join(work, "result")
			if kind != "link-parent" {
				must(t, os.Mkdir(work, 0700))
			}
			switch kind {
			case "regular":
				file(t, src, "ok")
			case "directory":
				must(t, os.Mkdir(src, 0700))
			case "fifo":
				must(t, syscall.Mkfifo(src, 0600))
			case "hardlink":
				must(t, os.Link(original, src))
			case "symlink":
				must(t, os.Symlink(original, src))
			case "link-parent":
				must(t, os.Symlink(target, work))
			case "link-root":
				link := filepath.Join(target, "link")
				must(t, os.Symlink(root, link))
				root = link
			}
			present, err := collect(root, []string{"work", "result"}, dst)
			if present != (kind == "regular") || (err == nil) != (kind == "regular" || kind == "missing") {
				t.Fatalf("present=%t err=%v", present, err)
			}
			data, err := os.ReadFile(dst)
			if (present && string(data) != "ok") || (!present && !os.IsNotExist(err)) {
				t.Fatal("unexpected snapshot")
			}
		})
	}
}

func TestReceipts(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HB_RUN", root)
	check := func(want int) {
		t.Helper()
		code, err := invalid()
		if err != nil || code != want {
			t.Fatalf("got %d %v; want %d", code, err, want)
		}
	}
	check(10)
	file(t, filepath.Join(root, "out/meta.json"), `{"model":"local"}`)
	check(10)
	valid := `{"successful_responses":1,"requests":2,"request_params":[{"requests":2,"params":{"model":"local"}}]}`
	for _, raw := range []string{valid, strings.Replace(valid, "local", "other", 1), strings.Replace(valid, ":2", ":1", 1), strings.Replace(valid, ":1", ":0", 1)} {
		file(t, filepath.Join(root, "usage.json"), raw)
		if raw == valid {
			check(0)
		} else {
			check(10)
		}
	}
}

func TestStandaloneFileProgram(t *testing.T) {
	root := t.TempDir()
	job := task{path: filepath.Join(root, "tasks/a"), artifact: "answer", out: t.TempDir(), python: "/no-interpreter"}
	job.Runtime = filepath.Join(root, "runtime")
	job.Command = []string{"bin/solve", "{harness}/prompt file", "a; b"}
	t.Setenv("HB_HARNESS", filepath.Join(root, "test harness"))
	for _, name := range []string{"HB_MODEL", "HB_MODEL_URL", "HB_MODEL_KEY"} {
		t.Setenv(name, "stub")
	}
	file(t, filepath.Join(root, "test harness/prompt file"), "example")
	file(t, filepath.Join(job.path, "instruction.md"), "test\n")
	file(t, filepath.Join(job.path, "environment/input"), "value")
	file(t, filepath.Join(job.Runtime, "bin/solve"), `#!/bin/sh
set -eu
read line
test "$line" = test
test "$2" = 'a; b'
test -f input
cat "$1" > answer
`)
	code, err := job.execute(true, nil)
	must(t, err)
	if code != 0 {
		t.Fatal(code)
	}
	must(t, job.finalize(strconv.Itoa(code)))
	tests := filepath.Join(job.path, "tests")
	file(t, filepath.Join(tests, "case/label"), "example")
	file(t, filepath.Join(tests, "grading.json"), `{"artifact":"answer","command":["./judge"]}`)
	file(t, filepath.Join(tests, "grading/judge"), `#!/bin/sh
set -eu
test -z "${HB_MODEL_KEY-}"
cmp "$HB_CASE_DIR/label" "$HB_SUBMISSION_DIR/answer"
printf '{"score":1}'
`)
	var log strings.Builder
	n, err := job.score(job.out, &log)
	must(t, err)
	if n != "1" {
		t.Fatalf("score %s, log %s", n, log.String())
	}
	for _, cmd := range []string{"./../outside", "/bin/true", "true", "./sub/../judge"} {
		must(t, dump(filepath.Join(tests, "grading.json"), grading{Artifact: "answer", Command: []string{cmd}}))
		if _, err := job.score(job.out, &log); err == nil {
			t.Fatal(cmd)
		}
	}
}

func TestPrivateScore(t *testing.T) {
	root := t.TempDir()
	tests := filepath.Join(root, "tests")
	product := t.TempDir()
	private := t.TempDir()
	t.Setenv("HB_PRIVATE_SCORE", private)
	t.Setenv("HB_PRODUCT", product)
	t.Setenv("HB_MODEL_KEY", "not-for-grader")
	job := task{path: root, artifact: "result", out: t.TempDir(), python: "/usr/bin/python3"}
	file(t, filepath.Join(tests, "case/label"), "ok")
	file(t, filepath.Join(tests, "grading.json"), `{"artifact":"result","command":["python3","score.py","{label}","{submission}"]}`)
	script := filepath.Join(tests, "grading/score.py")
	file(t, script, `import json, os, sys
from pathlib import Path
label, product = map(Path, sys.argv[1:])
assert 'HB_MODEL_KEY' not in os.environ and 'HOME' not in os.environ
assert label.stat().st_mode & 0o777 == 0o444
assert not product.exists() or product.stat().st_mode & 0o777 == 0o444
print('private diagnostic', file=sys.stderr)
print(json.dumps({'score': -3 if not product.exists() else int(product.read_bytes()==label.read_bytes())}))`)
	for _, s := range []struct{ value, want string }{{"", "-3"}, {"ok", "1"}, {"wrong", "0"}, {"ok", "1"}} {
		if s.value != "" {
			file(t, filepath.Join(product, "artifacts/work/result"), s.value)
		}
		var log strings.Builder
		value, err := job.score(product, &log)
		must(t, err)
		if value.String() != s.want || log.String() != "private diagnostic\n" {
			t.Fatalf("got %v log %q", value, log.String())
		}
	}
	code, err := job.privateScore()
	must(t, err)
	var output map[string]json.Number
	must(t, read(filepath.Join(job.out, "score.json"), &output))
	if code != 0 || len(output) != 1 || output["score"] != "1" {
		t.Fatal(output)
	}
	if _, err = job.privateScore(); err == nil {
		t.Fatal("overwrote private grader log")
	}
	job.out = t.TempDir()
	private = t.TempDir()
	t.Setenv("HB_PRIVATE_SCORE", private)
	file(t, script, `raise RuntimeError('private failure')`)
	code, err = job.privateScore()
	must(t, err)
	log, err := os.ReadFile(filepath.Join(private, "grader.log"))
	must(t, err)
	entries, err := os.ReadDir(job.out)
	must(t, err)
	if code != 1 || len(entries) != 0 || !strings.Contains(string(log), "private failure") {
		t.Fatal("failed grader must not produce a public result")
	}
}
