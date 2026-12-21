package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func store(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T, id string, deadline int) string {
	t.Helper()
	dir := filepath.Join(".hb/experiments", id, "state/ledger")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store(t, dir+"/lock", "")
	var rows strings.Builder
	prev := ""
	for seq, item := range []struct{ kind, data string }{
		{"experiment_started", fmt.Sprintf(`{"deadline":%d,"experiment":{"id":"%s"}}`, deadline, id)},
		{"plan_accepted", `{"hash":"nested","number":1e-07,"private":"<>&` + strings.Repeat("x", 70000) + `"}`},
		{"workflow_finished", `{"reached":true}`},
	} {
		rest := fmt.Sprintf(`,"kind":"%s","prev":"%s","seq":%d,"time":"2026-12-21T00:00:00+00:00"}`, item.kind, prev, seq)
		prefix := `{"data":` + item.data
		prev = fmt.Sprintf("%x", sha256.Sum256([]byte(prefix+rest)))
		fmt.Fprintf(&rows, "%s,\"hash\":\"%s\"%s\n", prefix, prev, rest)
	}
	store(t, dir+"/ledger.jsonl", rows.String())
	store(t, dir+"/head.json", `{"count":3,"hash":"`+prev+`"}`)
	return dir
}

func TestHistory(t *testing.T) {
	t.Chdir(t.TempDir())
	if rows, err := listExperiments(); err != nil || rows == nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	dir := fixture(t, "000001", 1)
	fixture(t, "000002", 2000000000)
	lock, err := os.Create(filepath.Join(dir, "../go.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	rows, err := listExperiments()
	if err != nil || len(rows) != 2 || rows[0].ID != "000002" || rows[0].Stage != "delivered" || rows[1].Stage != "running" || rows[1].Deadline != "1970-01-01T00:00:01+00:00" {
		t.Fatal(rows, err)
	}
	page, err := readHistory("000001", 1, 1)
	if err != nil || len(page.Events) != 1 || page.Events[0].Kind != "plan_accepted" || page.Count != 3 {
		t.Fatal(page, err)
	}
	if _, err = readHistory("000001", 4, 1); err == nil {
		t.Fatal("cursor past end")
	}
}

func TestProgress(t *testing.T) {
	t.Chdir(t.TempDir())
	fixture(t, "000001", 1)
	for _, args := range [][]string{nil, {"../other"}, {"000001", "--limit", "0"}, {"000001", "--limit", "1001"}, {"000001", "--from", "-1"}, {"000001", "--from", "4"}} {
		if _, _, err := progress(args); err == nil {
			t.Fatal(args)
		}
	}
	data, text, err := progress([]string{"000001", "--limit", "2"})
	raw, _ := json.Marshal(data)
	if err != nil || data["has_more"] != true || data["next_seq"] != 2 || strings.Contains(text+string(raw), "private") {
		t.Fatal(err, text)
	}
	data, _, err = progress([]string{"000001", "--from", "3"})
	if err != nil || data["has_more"] != false || len(data["events"].([]event)) != 0 {
		t.Fatal(err, data)
	}
}

func TestDamagedHistory(t *testing.T) {
	for _, name := range []string{"payload", "head", "link", "tail", "missing lock"} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			dir := fixture(t, "000001", 1)
			path := dir + "/ledger.jsonl"
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "payload":
				store(t, path, strings.Replace(string(raw), "true", "false", 1))
			case "head":
				store(t, dir+"/head.json", `{"count":3,"hash":""}`)
			case "tail":
				store(t, path, string(raw)+`{"unfinished":`)
			case "missing lock":
				err = os.Remove(dir + "/lock")
			case "link":
				if err = os.Rename(path, path+".real"); err == nil {
					err = os.Symlink("ledger.jsonl.real", path)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = readHistory("000001", 0, 1); err == nil {
				t.Fatal("accepted damaged history")
			}
			if _, err = listExperiments(); err == nil {
				t.Fatal("listed damaged history")
			}
		})
	}
}
