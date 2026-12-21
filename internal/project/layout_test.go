package project

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"harness-builder/internal/identity"
)

func TestProjectedTasks(t *testing.T) {
	root, draft := prepared(t)
	draft["evaluation"].(Object)["scores"] = []any{1, 0.25, 0}
	if _, _, err := Connect(root, "", bytes.NewReader(encode(t, draft)), true); err != nil {
		t.Fatal(err)
	}
	p, err := Load(root, "")
	if err != nil || p == nil {
		t.Fatal(err)
	}
	l, err := p.Layout()
	if err != nil {
		t.Fatal(err)
	}
	if err = l.CheckLayout(l.Tasks, l.Checks); err != nil {
		t.Fatal(err)
	}
	if err = l.CheckLayout(Object{}, l.Checks); err == nil {
		t.Fatal("accepted incomplete preview")
	}
	parent := t.TempDir()
	stage, err := l.Stage(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range p.Cases {
		task := filepath.Join(stage, "tasks", item.ID)
		tree, err := identity.Tree(task)
		if err != nil || tree != l.Tasks[item.ID].(Object)["tree"] {
			t.Fatal(tree, err)
		}
		tests, err := identity.Tree(filepath.Join(task, "tests"))
		if err != nil {
			t.Fatal(err)
		}
		verifier, err := identity.Digest(Object{"files": tests, "config": Object{}, "environment": Object{"workdir": "/work", "hb_native": true}, "artifacts": []any{"/work/result.json"}})
		if err != nil || verifier != l.Tasks[item.ID].(Object)["verifier"] {
			t.Fatal(verifier, err)
		}
		for _, sample := range []string{"wrong", "reference"} {
			got, err := identity.Tree(filepath.Join(stage, "private", item.ID, sample))
			if err != nil || got != l.Checks[item.ID].(Object)[sample] {
				t.Fatal(got, err)
			}
		}
		for _, file := range []string{"verify.py", "test.sh"} {
			if _, err = os.Lstat(filepath.Join(task, "tests", file)); !os.IsNotExist(err) {
				t.Fatal(file, err)
			}
		}
	}
	put(t, root, "inputs/holdout/H01.txt", "changed after preview")
	if _, err = l.Stage(parent); err == nil {
		t.Fatal("published changed input")
	}
	contents, err := os.ReadDir(parent)
	if err != nil || len(contents) != 1 || contents[0].Name() != filepath.Base(stage) {
		t.Fatal(contents, err)
	}
}
