package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"harness-builder/internal/experiment"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
)

func TestParseStaticInheritedAssetFlags(t *testing.T) {
	opts, err := parseStatic([]string{
		"optimize",
		"--time-limit", "30m",
		"--researcher", "r1",
		"--experience", "e0",
		"--experience=e1",
		"--skills", "./sk1",
		"--skills=./sk2",
		"--memory-pack", "./pack.json",
	})
	if err != nil {
		t.Fatal(err)
	}
	if opts.assets.Researcher != "r1" || opts.assets.MemoryPack != "./pack.json" ||
		len(opts.assets.Experience) != 2 || len(opts.assets.Skills) != 2 {
		t.Fatalf("unexpected parsed asset options: %#v", opts.assets)
	}
	// Duplicate single-valued --researcher or --memory-pack rejected.
	if _, err := parseStatic([]string{"optimize", "--researcher", "r0", "--researcher", "r1"}); err == nil {
		t.Fatal("accepted duplicate --researcher")
	}
	if _, err := parseStatic([]string{"optimize", "--memory-pack", "a.json", "--memory-pack", "b.json"}); err == nil {
		t.Fatal("accepted duplicate --memory-pack")
	}
}

func TestSkillResearcherAndAssetsCLICommands(t *testing.T) {
	root := t.TempDir()
	state := rootExportFixture(t, root, "000001")
	// Add a verified r0 researcher snapshot to state so researcher export & assets list find it.
	r0Dir := filepath.Join(state, "researcher/versions/r0")
	if err := os.MkdirAll(r0Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r0Dir, "GUIDE.md"), []byte("cli researcher\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r0Hash, err := identity.Tree(r0Dir)
	if err != nil {
		t.Fatal(err)
	}
	r0Meta, _ := json.Marshal(map[string]any{"version": "r0", "hash": r0Hash, "created": "2026-12-25T00:00:00+00:00", "note": "cli r0"})
	if err := os.WriteFile(r0Dir+".json", r0Meta, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Append(filepath.Join(state, "ledger"), []ledger.Entry{{Kind: "researcher_saved", Data: r0Meta}}); err != nil {
		t.Fatal(err)
	}

	// Create an external Agent Skill directory to import.
	extSkill := filepath.Join(t.TempDir(), "spice-op-check")
	if err := os.MkdirAll(filepath.Join(extSkill, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extSkill, "SKILL.md"), []byte("---\nname: spice-op-check\n---\n# Check OP\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extSkill, "scripts/op.py"), []byte("print('op')\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWd) }()

	// 1. skill import -> status candidate
	stdout, code, handled := captureArchiveRun(t, func() (int, bool) {
		return assetsCommandsCLI([]string{"--json", "skill", "import", extSkill, "--dependencies", "python3,ngspice", "--task-type", "analog.op"})
	})
	if !handled || code != 0 {
		t.Fatalf("skill import: handled=%v code=%d out=%s", handled, code, stdout)
	}
	var impEnv map[string]any
	if err := json.Unmarshal([]byte(stdout), &impEnv); err != nil || impEnv["ready"] != true {
		t.Fatalf("bad skill import json: %#v err=%v", impEnv, err)
	}
	if impEnv["skill"].(map[string]any)["status"] != "candidate" {
		t.Fatalf("imported skill must start as candidate: %#v", impEnv)
	}

	// 2. skill promote -> validated
	stdout, code, handled = captureArchiveRun(t, func() (int, bool) {
		return assetsCommandsCLI([]string{"--json", "skill", "promote", "spice-op-check", "--status", "validated", "--reason", "passed check"})
	})
	if !handled || code != 0 {
		t.Fatalf("skill promote: handled=%v code=%d out=%s", handled, code, stdout)
	}

	// 3. skill list
	stdout, code, handled = captureArchiveRun(t, func() (int, bool) {
		return assetsCommandsCLI([]string{"--json", "skill", "list"})
	})
	if !handled || code != 0 {
		t.Fatalf("skill list: handled=%v code=%d out=%s", handled, code, stdout)
	}
	var listEnv map[string]any
	_ = json.Unmarshal([]byte(stdout), &listEnv)
	skItems := listEnv["skills"].([]any)
	if len(skItems) != 1 || skItems[0].(map[string]any)["status"] != "validated" {
		t.Fatalf("unexpected skill list: %#v", listEnv)
	}

	// 4. skill export
	skExportDir := filepath.Join(t.TempDir(), "sk-exp")
	stdout, code, handled = captureArchiveRun(t, func() (int, bool) {
		return assetsCommandsCLI([]string{"--json", "skill", "export", "spice-op-check", skExportDir})
	})
	if !handled || code != 0 {
		t.Fatalf("skill export: handled=%v code=%d out=%s", handled, code, stdout)
	}
	if _, err := os.Stat(filepath.Join(skExportDir, "spice-op-check/SKILL.md")); err != nil {
		t.Fatalf("missing exported SKILL.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(skExportDir, "skill.json")); err != nil {
		t.Fatalf("missing sidecar skill.json: %v", err)
	}

	// 5. researcher export
	resExportDir := filepath.Join(t.TempDir(), "res-exp")
	stdout, code, handled = captureArchiveRun(t, func() (int, bool) {
		return assetsCommandsCLI([]string{"--json", "researcher", "export", resExportDir, "--version", "r0", "--experiment", "000001"})
	})
	if !handled || code != 0 {
		t.Fatalf("researcher export: handled=%v code=%d out=%s", handled, code, stdout)
	}
	if _, err := os.Stat(filepath.Join(resExportDir, "manifest.json")); err != nil {
		t.Fatalf("missing researcher manifest.json: %v", err)
	}

	// 6. assets list
	stdout, code, handled = captureArchiveRun(t, func() (int, bool) {
		return assetsCommandsCLI([]string{"--json", "assets", "list", "--experiment", "000001"})
	})
	if !handled || code != 0 {
		t.Fatalf("assets list: handled=%v code=%d out=%s", handled, code, stdout)
	}
	var assetsEnv map[string]any
	if err := json.Unmarshal([]byte(stdout), &assetsEnv); err != nil || assetsEnv["stage"] != "assets" || assetsEnv["ready"] != true {
		t.Fatalf("bad assets list json: %#v err=%v", assetsEnv, err)
	}
	if len(assetsEnv["researchers"].([]any)) != 1 || len(assetsEnv["experience"].([]any)) != 1 || len(assetsEnv["skills"].([]any)) != 1 {
		t.Fatalf("assets list missing expected items: %#v", assetsEnv)
	}

	// 7. usage error -> exit 2
	_, code, handled = captureArchiveRun(t, func() (int, bool) {
		return assetsCommandsCLI([]string{"--json", "researcher", "export"})
	})
	if !handled || code != 2 {
		t.Fatalf("expected exit 2 for bad researcher export usage, got code=%d", code)
	}
}

func TestEndToEndInheritedAssetsFreezeLockVerifyAndResume(t *testing.T) {
	p := staticFixture(t)
	ctx := t.Context()

	ext := t.TempDir()
	resDir := filepath.Join(ext, "res")
	expDir := filepath.Join(ext, "exp")
	skDir := filepath.Join(ext, "analog-op")
	mpFile := filepath.Join(ext, "pack.json")
	for _, d := range []string{resDir, expDir, skDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(resDir, "GUIDE.md"), []byte("sweep bias first\n"), 0o600)
	_ = os.WriteFile(filepath.Join(expDir, "GUIDE.md"), []byte("# Observation\n\ncascode note\n"), 0o600)
	_ = os.WriteFile(filepath.Join(skDir, "SKILL.md"), []byte("---\nname: analog-op\n---\n# OP Check\n"), 0o600)
	_ = os.WriteFile(mpFile, []byte(`{"pack_id":"ctx_e2e","strong":[{"principle_id":"p1","statement":"check PM"}]}`), 0o600)

	// Re-resolve cleanly before binding assets + configuring experiment.
	p, err := resolveStatic("")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.BindAssets(plan.AssetOptions{
		Researcher: resDir,
		Experience: []string{expDir},
		Skills:     []string{skDir},
		MemoryPack: mpFile,
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.Configure("90s", "1m"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Qualify(ctx, "", nil); err != nil {
		t.Fatal(err)
	}
	approval, err := experiment.ApprovalID(p, "baseline")
	if err != nil {
		t.Fatal(err)
	}
	sess, err := experiment.OpenUntil(ctx, p, approval, "test-v", nil, "baseline")
	if err != nil {
		t.Fatal(err)
	}
	stateDir := sess.State
	t.Cleanup(func() {
		_ = filepath.WalkDir(filepath.Dir(stateDir), func(path string, e os.DirEntry, err error) error {
			if err == nil && e.IsDir() {
				_ = os.Chmod(path, 0o700)
			}
			return nil
		})
	})
	sess.Close()

	// Verify lock.json exists and Verify(stateDir) passes cleanly.
	if _, err := os.Stat(filepath.Join(stateDir, "lock.json")); err != nil {
		t.Fatalf("missing state/lock.json: %v", err)
	}
	probs, err := experiment.Verify(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if frozen, ok := probs["frozen"].([]string); ok && len(frozen) > 0 {
		t.Fatalf("unexpected frozen issues after OpenUntil: %v", frozen)
	}

	// Resume WITHOUT repeating asset CLI flags must restore frozen assets and match plan_id!
	pResume, err := resolveStatic("")
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := experiment.Resume(pResume, "000001")
	if err != nil {
		t.Fatalf("Resume without repeating CLI asset flags failed: %v", err)
	}
	resumed.Close()
	if pResume.ID != p.ID {
		t.Fatalf("resumed plan ID %s != original %s", pResume.ID, p.ID)
	}

	// Tamper with lock.json (strip skills) and verify Verify(stateDir) catches it.
	_ = os.Chmod(filepath.Join(stateDir, "lock.json"), 0o600)
	rawLock, _ := os.ReadFile(filepath.Join(stateDir, "lock.json"))
	var lockMap map[string]any
	_ = json.Unmarshal(rawLock, &lockMap)
	lockMap["inputs"].(map[string]any)["assets"].(map[string]any)["skills"] = []any{}
	tampered, _ := json.Marshal(lockMap)
	_ = os.WriteFile(filepath.Join(stateDir, "lock.json"), tampered, 0o400)
	probsAfter, err := experiment.Verify(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if frozenAfter, _ := probsAfter["frozen"].([]string); len(frozenAfter) == 0 {
		t.Fatalf("expected Verify to catch tampered lock.json assets, got %#v", probsAfter)
	}
}
