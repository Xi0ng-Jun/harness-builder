package project

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"
	"harness-builder/internal/identity"
	"harness-builder/internal/site"
)

func put(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func prepared(t *testing.T) (string, Object) {
	t.Helper()
	root := fixture(t)
	put(t, root, "inputs/holdout/H01.txt", "reserved")
	put(t, root, "answers/dev/订单.json", `{"x":"a"}`)
	put(t, root, "answers/holdout/H01.json", `{"x":"b"}`)
	put(t, root, "weights.score.json", `{"type":"weighted-strings-v1","weights":{"x":1}}`)
	put(t, root, "wrong.json", `{"x":"c"}`)
	if _, err := site.Prepare(root, site.Options{Local: true, Apply: true, Model: "offline"}); err != nil {
		t.Fatal(err)
	}
	row, err := DiscoverPortable(root, "")
	if err != nil {
		t.Fatal(err)
	}
	draft := row["draft"].(Object)
	draft["evaluation"].(Object)["scores"] = []int{1, 0, 0}
	return root, draft
}

func encode(t *testing.T, data Object) []byte {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestConnectUntil(t *testing.T) {
	root, draft := prepared(t)
	raw := encode(t, draft)
	path := filepath.Join(root, "project.toml")
	if _, _, err := ConnectUntil(t.Context(), root, "", bytes.NewReader(raw), true, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	end := time.Now().Unix() + 60
	if _, _, err := ConnectUntil(t.Context(), root, "", bytes.NewReader(raw), true, end); err != nil {
		t.Fatal(err)
	}
	if p, err := Load(root, ""); err != nil || p == nil || p.Deadline != end {
		t.Fatal(p, err)
	}
	for _, value := range []string{"true", "0", "-1", "1.5", "253402300799", `"123"`} {
		put(t, root, "project.toml", "deadline = "+value+"\n")
		if _, err := Load(root, ""); err == nil || !strings.Contains(err.Error(), "deadline") {
			t.Fatal(value, err)
		}
	}
}

func TestExclusiveConnect(t *testing.T) {
	root, draft := prepared(t)
	draft["limits"] = Object{"run_budget": Object{}, "parallel_runs": 2}
	// Expected values are supplied by the operator; qualification, not intake,
	// is responsible for detecting a mismatch with the measured score.
	draft["evaluation"].(Object)["scores"] = []any{2, 0.25, -1}
	raw := encode(t, draft)
	row, fallback, err := Connect(root, "", bytes.NewReader(raw), false)
	if err != nil || fallback != nil || row["created"] != false {
		t.Fatal(row, err)
	}
	budget := row["budget"].(Object)
	if len(budget["per_run"].(Object)) != 1 || budget["exam"].(Object)["max_runs"] != 4 {
		t.Fatal(budget)
	}
	path := filepath.Join(root, "project.toml")
	if _, err = os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	results := make(chan error, 12)
	for range cap(results) {
		go func() { _, _, err := Connect(root, "", bytes.NewReader(raw), true); results <- err }()
	}
	successes := 0
	for range cap(results) {
		if err := <-results; err == nil {
			successes++
		} else if !errors.Is(err, existsError) {
			t.Fatal(err)
		}
	}
	if successes != 1 {
		t.Fatal(successes)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved Object
	if err = toml.Unmarshal(content, &saved); err != nil {
		t.Fatal(err)
	}
	scores := saved["evaluation"].(Object)["scores"].([]any)
	if scores[0] != int64(2) || scores[1] != 0.25 || scores[2] != int64(-1) {
		t.Fatal(scores)
	}
	if tmp, _ := filepath.Glob(filepath.Join(root, ".hb-config-*")); len(tmp) != 0 {
		t.Fatal(tmp)
	}
}

func TestRefuseDraft(t *testing.T) {
	root, draft := prepared(t)
	raw := encode(t, draft)
	for _, change := range [][2]string{
		{`"format":2`, `"format":2,"format":2`}, {`"format":2`, `"format":2,"Name":"shadow"`},
		{`"format":2`, `"format":2,"deadline":1`}, {`"requests":40`, `"requests":0`},
		{`"model":"offline"`, `"model":"<choose>"`}, {`"scores":[1,0,0]`, `"scores":[1,1,0]`},
		{`"scores":[1,0,0]`, `"scores":[1,null,0]`}, {`"prompt.txt"`, `"answers/dev/订单.json"`},
		{`"prompt.txt"`, `"notes/../prompt.txt"`}, {`"env":{}`, `"env":{"key":"TEST_KEY"}`},
		{`"paths":["notes"]`, `"paths":["answers"]`}, {`"artifact":"result.json"`, `"artifact":"input.txt"`},
		{`"format":2`, `"format":2,"limits":{"run_budget":{"unknown":1}}`},
		{`"env":{}`, `"env":{},"hours_per_task":0.00001`},
	} {
		input := strings.Replace(string(raw), change[0], change[1], 1)
		if _, fallback, err := Connect(root, "", strings.NewReader(input), true); err == nil || fallback != nil {
			t.Fatal(change, err)
		}
		if _, err := os.Lstat(filepath.Join(root, "project.toml")); !os.IsNotExist(err) {
			t.Fatal(change, err)
		}
	}
}

func TestProtectSplit(t *testing.T) {
	for _, name := range []string{"identical", "wrong", "duplicate-key", "group", "source", "digest", "family", "missing-label", "link", "symlink", "credential", "damaged-log"} {
		t.Run(name, func(t *testing.T) {
			root, draft := prepared(t)
			tasks := draft["tasks"].(Object)
			switch name {
			case "identical":
				put(t, root, "inputs/dev/订单.txt", "reserved")
			case "wrong":
				put(t, root, "wrong.json", `{"x":"b"}`)
			case "duplicate-key":
				put(t, root, "wrong.json", `{"x":"c","x":"d"}`)
			case "group":
				tasks["groups"] = Object{tasks["practice"].([]string)[0]: "H01"}
			case "source", "digest", "family":
				row := Object{"mode": "paired", "source": "other", "digest": "other", "group": nil, "time": "before", "plan_id": "old"}
				switch name {
				case "source":
					row["source"] = "inputs/holdout/H01.txt"
				case "digest":
					digest, err := identity.File(filepath.Join(root, "inputs/holdout/H01.txt"))
					if err != nil {
						t.Fatal(err)
					}
					row["digest"] = digest
				case "family":
					tasks["groups"] = Object{"H01": "group"}
					row["group"] = "group"
				}
				put(t, root, ".hb/exposures.jsonl", string(encode(t, row))+"\n")
			case "damaged-log":
				put(t, root, ".hb/exposures.jsonl", "{")
			case "missing-label":
				if err := os.Remove(filepath.Join(root, "answers/holdout/H01.json")); err != nil {
					t.Fatal(err)
				}
			case "credential":
				put(t, root, "notes/.env.dev", "sensitive")
			case "link", "symlink":
				link := os.Link
				if name == "symlink" {
					link = os.Symlink
				}
				if err := link(filepath.Join(root, "answers/holdout/H01.json"), filepath.Join(root, "notes/extra")); err != nil {
					t.Fatal(err)
				}
			}
			if _, fallback, err := Connect(root, "", bytes.NewReader(encode(t, draft)), true); err == nil || fallback != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(filepath.Join(root, "project.toml")); !os.IsNotExist(err) {
				t.Fatal(err)
			}
		})
	}
}

func TestExternalDraftPreserved(t *testing.T) {
	root, draft := prepared(t)
	draft["evaluation"].(Object)["rule"] = "original.py"
	raw := append(encode(t, draft), '\n')
	row, fallback, err := Connect(root, "", bytes.NewReader(raw), true)
	if err != nil || row != nil || !bytes.Equal(fallback, raw) {
		t.Fatal(row, err)
	}
	if err = os.Symlink("missing", filepath.Join(root, "project.toml")); err != nil {
		t.Fatal(err)
	}
	for _, apply := range []bool{false, true} {
		if _, _, err = Connect(root, "", nil, apply); !errors.Is(err, existsError) {
			t.Fatal(err)
		}
	}
}
