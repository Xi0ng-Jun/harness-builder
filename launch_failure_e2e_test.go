package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestV1NativeProductLaunchFailure exercises a real launch failure through the
// full native lifecycle: qualification probes --version successfully, then the
// product interpreter disappears before Baseline. The product script itself
// is unchanged, so plan and identity checks pass, but exec of the product
// fails inside _launch. The failure marker written by products.go must survive
// the worker's initial metadata write and finalize.
func TestV1NativeProductLaunchFailure(t *testing.T) {
	interpDir := t.TempDir()
	interp := filepath.Join(interpDir, "sh")
	if err := os.Symlink("/bin/sh", interp); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!%s
if [ "$1" = "--version" ]; then echo "0.2.2-rc.3"; exit 0; fi
exit 0
`, interp)

	_, s, rt, cancel := writeFinalizeProject(t, "dsh", script, "", 0.00025, true)
	defer cancel()
	// Version probing happened during Qualify. Remove only the interpreter
	// link outside the product runtime, leaving runtime files identical.
	if err := os.Remove(interp); err != nil {
		t.Fatal(err)
	}
	runErr := rt.Baseline()
	rt.Stop()
	s.Close()

	runsDir := filepath.Join(s.State, "dev/runs")
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatalf("expected at least one baseline run, got none (baseline err=%v)", runErr)
	}
	var sawInvalid bool
	for _, entry := range entries {
		run := filepath.Join(runsDir, entry.Name())
		meta := readObject(t, filepath.Join(run, "out/meta.json"))
		if meta["agent_started"] != false || meta["launch_failed"] != true {
			t.Fatalf("%s: products.go launch failure marker overwritten: %v", entry.Name(), meta)
		}
		if meta["collection_status"] != "not_started" || meta["submitted"] != false {
			t.Fatalf("%s: unexpected collection state: %v", entry.Name(), meta)
		}
		record := readObject(t, filepath.Join(run, "record.json"))
		invalid := record["invalid"].(map[string]any)
		if invalid["verdict"] != "invalid" {
			t.Fatalf("%s: expected invalid verdict, got %v", entry.Name(), invalid)
		}
		reason, _ := invalid["reason"].(string)
		if !strings.Contains(reason, "solver did not start") {
			t.Fatalf("%s: failure reason = %q, want solver did not start", entry.Name(), reason)
		}
		usage := record["usage"]
		if usage != nil {
			um, _ := usage.(map[string]any)
			if req := fmt.Sprint(um["requests"]); req != "0" {
				t.Fatalf("%s: expected no model requests, got %v", entry.Name(), usage)
			}
		}
		sawInvalid = true
	}
	if !sawInvalid {
		t.Fatal("no invalid launch-failure run recorded")
	}
}
