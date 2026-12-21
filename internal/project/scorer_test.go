package project

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWrongExamples(t *testing.T) {
	for _, pair := range [][2]string{
		{`{"a":1}`, `{"a":1.0}`}, {`{"a":true}`, `{"a":1}`}, {`{"a":1}`, `{"b":2}`},
		{`{"a":{"value":1}}`, `{"a":{"value":"1"}}`}, {`[1,2]`, `[1.0,2]`},
		{`{"a":1}`, "not json"}, {"answer", "  answer\n"}, {"answer", "[]"}, {"answer", ""},
	} {
		if checkWrong([]byte(pair[0]), []byte(pair[1])) == nil {
			t.Fatal("accepted", pair)
		}
	}
	for _, pair := range [][2]string{{"answer", "different"}, {`[1]`, `[true,2]`}, {`{"a":1}`, `{"a":0.25}`}, {`9007199254740993`, `9007199254740992`}} {
		if err := checkWrong([]byte(pair[0]), []byte(pair[1])); err != nil {
			t.Fatal(pair, err)
		}
	}
}

func TestPairedPythonOptions(t *testing.T) {
	root, draft := prepared(t)
	grade := draft["evaluation"].(Object)
	check := func() error {
		_, fallback, err := ConnectUntil(t.Context(), root, "", bytes.NewReader(encode(t, draft)), false, 0)
		if fallback != nil {
			t.Fatal("unexpected adapter fallback")
		}
		return err
	}
	grade["field"] = "custom"
	if check() == nil {
		t.Fatal("overrode weighted field")
	}
	grade["rule"] = "metric.py"
	put(t, root, "metric.py", "   \n")
	if check() == nil {
		t.Fatal("accepted empty scorer")
	}
	put(t, root, "metric.py", "raise RuntimeError('never run during intake')")
	for _, args := range [][]string{{}, {"{label}"}, {"{label}", "{submission}", "{extra}"}, {"{submission}", "{label}", " "}} {
		grade["args"] = args
		if err := check(); err == nil || !strings.Contains(err.Error(), "ARGUMENTS_REQUIRED") {
			t.Fatal(args, err)
		}
	}
	delete(grade, "args")
	if err := check(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ConnectUntil(t.Context(), root, "", bytes.NewReader(encode(t, draft)), true, 0); err != nil {
		t.Fatal(err)
	}
	p, err := Load(root, "")
	if err != nil || p.Program()["score_field"] != "custom" || strings.Join(p.Evaluation.Args, " ") != "{label} {submission}" {
		t.Fatal(p, err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "project.toml"))
	if err != nil || bytes.Contains(raw, []byte("args =")) {
		t.Fatal(string(raw), err)
	}
	t.Setenv("HB_PROJECT_PYTHON", "relative/interpreter")
	if _, err = p.Layout(); err == nil || !strings.Contains(err.Error(), "PYTHON_REQUIRED") {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HB_PROJECT_PYTHON", exe)
	layout, err := p.Layout()
	if err != nil {
		t.Fatal(err)
	}
	put(t, root, "metric.py", "changed after preview")
	if _, err = layout.Stage(t.TempDir()); err == nil {
		t.Fatal("accepted scorer changed after preview")
	}
}
