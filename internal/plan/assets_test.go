package plan

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"harness-builder/internal/identity"
	"harness-builder/internal/project"
	"harness-builder/internal/site"
)

func TestExtractMemoryPackItemsStrongWeakPartitions(t *testing.T) {
	raw := []byte(`{
		"pack_id": "ctx_pack_99",
		"strong": [
			{"principle_id": "prin_1", "statement": "Always check phase margin >= 60 deg"}
		],
		"weak": [
			{"memory_id": "mem_7", "content": "Try cascode tail source for CMRR"}
		]
	}`)
	decoded, err := identity.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	items := extractMemoryPackItems(decoded.(Object))
	if len(items) != 2 {
		t.Fatalf("expected 2 extracted items, got %#v", items)
	}
	first := items[0].(Object)
	second := items[1].(Object)
	if first["record_id"] != "prin_1" || second["record_id"] != "mem_7" {
		t.Fatalf("unexpected record_ids: %#v", items)
	}

	// Live agent-experience-memory v1.1.0 nested sections.{strong,weak} and search results.
	v11Raw := []byte(`{
		"pack_id": "inj_2b9f01",
		"task_match": {"task_type": "eda.rtl_design", "confidence": 0.91},
		"sections": {
			"strong": [{"id": "pr_001", "statement": "Run verilator --lint-only before full sim"}],
			"weak": [{"memory": {"id": "mem_3ab1c9", "content": "Reset polarity mismatch in async FIFO"}}]
		}
	}`)
	v11Decoded, err := identity.Decode(v11Raw)
	if err != nil {
		t.Fatal(err)
	}
	v11Items := extractMemoryPackItems(v11Decoded.(Object))
	if len(v11Items) != 2 || v11Items[0].(Object)["record_id"] != "pr_001" || v11Items[1].(Object)["record_id"] != "mem_3ab1c9" {
		t.Fatalf("expected nested sections items, got %#v", v11Items)
	}
}

func TestBindAssetsOverlapAndDigestChange(t *testing.T) {
	root := t.TempDir()
	if _, err := site.Prepare(root, site.Options{Local: true, Apply: true, Model: "offline"}); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"tickets/dev", "tickets/holdout", "answers/dev", "answers/holdout", "private"} {
		if err := os.MkdirAll(filepath.Join(root, rel), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(root, "prompt.txt"), []byte("classify ticket\n"), 0o600)
	_ = os.WriteFile(filepath.Join(root, "wrong.json"), []byte(`{"category":"wrong"}`), 0o600)
	_ = os.WriteFile(filepath.Join(root, "README.md"), []byte("# Rule\nExact match on category.\n"), 0o600)
	_ = os.WriteFile(filepath.Join(root, "weights.score.json"), []byte(`{"type":"weighted-strings-v1","weights":{"category":1}}`), 0o600)
	_ = os.WriteFile(filepath.Join(root, "tickets/dev/a.txt"), []byte("billing issue\n"), 0o600)
	_ = os.WriteFile(filepath.Join(root, "tickets/holdout/b.txt"), []byte("login issue\n"), 0o600)
	_ = os.WriteFile(filepath.Join(root, "answers/dev/a.json"), []byte(`{"category":"billing"}`), 0o600)
	_ = os.WriteFile(filepath.Join(root, "answers/holdout/b.json"), []byte(`{"category":"auth"}`), 0o600)

	disc, err := project.DiscoverPortable(root, "")
	if err != nil {
		t.Fatal(err)
	}
	draft := disc["draft"].(Object)
	draft["evaluation"].(Object)["scores"] = []int{1, 0, 0}
	rawDraft, _ := json.Marshal(draft)
	if _, fb, err := project.Connect(root, "", bytes.NewReader(rawDraft), true); err != nil || fb != nil {
		t.Fatalf("Connect: err=%v fb=%v", err, fb)
	}
	proj, err := project.Load(root, "")
	if err != nil {
		t.Fatal(err)
	}
	method := Object{"name": "default", "method_id": "m1", "protocol": 1, "templates": Object{}}
	basePlan, err := ResolveDraft(proj, method)
	if err != nil {
		t.Fatal(err)
	}
	origID := basePlan.ID

	// Prepare external assets.
	extDir := t.TempDir()
	resDir := filepath.Join(extDir, "r-ext")
	expDir := filepath.Join(extDir, "e-ext")
	skDir := filepath.Join(extDir, "my-skill")
	mpPath := filepath.Join(extDir, "pack.json")
	for _, d := range []string{resDir, expDir, skDir} {
		_ = os.MkdirAll(d, 0o700)
	}
	_ = os.WriteFile(filepath.Join(resDir, "GUIDE.md"), []byte("researcher v1\n"), 0o600)
	_ = os.WriteFile(filepath.Join(expDir, "GUIDE.md"), []byte("# Observation\n\nnote\n"), 0o600)
	_ = os.WriteFile(filepath.Join(skDir, "SKILL.md"), []byte("---\nname: my-skill\n---\n# Skill\n"), 0o600)
	_ = os.WriteFile(mpPath, []byte(`{"pack_id":"p1","items":[{"record_id":"m1","content":"c1"}]}`), 0o600)

	if err := basePlan.BindAssets(AssetOptions{
		Researcher: resDir,
		Experience: []string{expDir},
		Skills:     []string{skDir},
		MemoryPack: mpPath,
	}); err != nil {
		t.Fatal(err)
	}
	if basePlan.ID == origID {
		t.Fatal("BindAssets must change plan_id")
	}
	boundID := basePlan.ID

	// Changing memory pack content changes plan_id.
	_ = os.WriteFile(mpPath, []byte(`{"pack_id":"p1","items":[{"record_id":"m1","content":"c2-modified"}]}`), 0o600)
	plan2, err := ResolveDraft(proj, method)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan2.BindAssets(AssetOptions{
		Researcher: resDir,
		Experience: []string{expDir},
		Skills:     []string{skDir},
		MemoryPack: mpPath,
	}); err != nil {
		t.Fatal(err)
	}
	if plan2.ID == boundID {
		t.Fatal("plan_id did not change when memory pack item content changed")
	}

	// Overlapping project/private must be refused.
	privSkill := filepath.Join(root, "private/leak-skill")
	_ = os.MkdirAll(privSkill, 0o700)
	_ = os.WriteFile(filepath.Join(privSkill, "SKILL.md"), []byte("# leak\n"), 0o600)
	plan3, _ := ResolveDraft(proj, method)
	if err := plan3.BindAssets(AssetOptions{Skills: []string{privSkill}}); err == nil {
		t.Fatal("accepted skill overlapping project private directory")
	}
	// JSON serialization sanity check on Summary["assets"]
	if _, err := json.Marshal(plan2.Summary["assets"]); err != nil {
		t.Fatal(err)
	}
}
