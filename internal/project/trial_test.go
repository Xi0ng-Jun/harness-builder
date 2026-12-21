package project

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-builder/internal/identity"
)

func TestTrialSplitLocks(t *testing.T) {
	for _, test := range []string{"reserved", "group", "damaged", "renamed", "unchanged", "hardlink"} {
		t.Run(test, func(t *testing.T) {
			root, draft := prepared(t)
			p, _, err := parseDraft(root, "", encode(t, draft))
			if err != nil {
				t.Fatal(err)
			}
			id := p.Tasks.Practice[0]
			hold := "H01"
			state := "state"
			switch test {
			case "reserved":
				id, hold = hold, id
			case "group":
				p.Cases[0].Group = "reserved-group"
			case "renamed", "unchanged":
				state = ".hb/experiments/000001/state"
				source, err := os.ReadFile(filepath.Join(root, p.Cases[0].Source))
				if err != nil {
					t.Fatal(err)
				}
				if test == "unchanged" {
					source = []byte("different input")
				}
				put(t, root, state+"/frozen/scenario/tasks/H01/environment/input.txt", string(source))
			case "hardlink":
				put(t, root, ".hb/exposures.jsonl", "")
				if err := os.Link(filepath.Join(root, ".hb/exposures.jsonl"), filepath.Join(root, "other")); err != nil {
					t.Fatal(err)
				}
				if err := p.checkExposures(); err == nil {
					t.Fatal("linked exposure log accepted")
				}
				return
			}
			lock := identity.SplitLock([]string{id}, []string{hold}, map[string]string{id: id, hold: "reserved-group"})
			if test == "damaged" {
				lock["hash"] = "invalid"
			}
			put(t, root, state+"/split.lock.json", string(encode(t, lock)))
			_, _, err = p.SelectTrial(p.Tasks.Practice[0])
			if test == "unchanged" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "locked") {
				t.Fatal(err)
			}
		})
	}
}
