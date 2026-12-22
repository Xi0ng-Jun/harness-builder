package products

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func readRoute(t *testing.T, path string) map[string]map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("invalid route.yml JSON: %v", err)
	}
	out := map[string]map[string]any{}
	for _, r := range rows {
		out[r["id"].(string)] = r
	}
	return out
}

func TestDSHSolverPluginsAndRoute(t *testing.T) {
	for _, edited := range []bool{false, true} {
		tmp := t.TempDir()
		rt := fakeRuntime(t, filepath.Join(tmp, "rt"))
		harness := filepath.Join(tmp, "harness")
		write(t, filepath.Join(harness, "plugins/sub/tool.mjs"), "export default {}\n", 0o644)
		patch := filepath.Join(harness, "plugins/cordis.patch.json")
		write(t, patch, `[{"insert":[{"id":"hb-local-tool","name":"./sub/tool.mjs","config":{"k":"v"}}]}]`, 0o644)
		if edited {
			if err := os.MkdirAll(filepath.Join(harness, "product"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		logs := filepath.Join(tmp, "logs")
		fixed := fixedFile(t, tmp, "dsh-model", map[string]any{"reasoning_effort": "high"})
		secret := "hb-dsh-secret"
		env := []string{
			"HB_PRODUCT_RUNTIME=" + rt,
			"HB_PRODUCT_SETTINGS=" + fixed,
			"HB_HARNESS=" + harness,
			"HB_LOGS=" + logs,
			"HB_MODEL_URL=http://127.0.0.1:12345",
			"HB_MODEL_KEY=" + secret,
			"DSH_STALE=drop",
			"DEEPSEEK_OLD=drop",
		}
		plan, err := Launch("dsh", nil, env)
		if err != nil {
			t.Fatalf("Launch(edited=%v): %v", edited, err)
		}
		wantBin := "dsh"
		if edited {
			wantBin = "dsh-from-snapshot"
		}
		if plan.Argv[0] != filepath.Join(rt, "bin", wantBin) {
			t.Fatalf("binary = %s, want %s", plan.Argv[0], wantBin)
		}
		home := filepath.Join(logs, "dsh-home")
		routePath := filepath.Join(home, "route.yml")
		wantArgs := []string{"headless", "--patch", patch, "--patch", routePath, "--json", "--permission-mode", "danger-full-access", "--approval-policy", "never", "-"}
		if !slices.Equal(plan.Argv[1:], wantArgs) {
			t.Fatalf("args = %v, want %v", plan.Argv[1:], wantArgs)
		}
		if strings.Contains(strings.Join(plan.Argv, " "), secret) {
			t.Fatal("secret leaked in argv")
		}
		em := envMap(t, plan.Env)
		if em["DSH_HOME"] != home || em["DSH_TELEMETRY_DISABLED"] != "1" || em["DEEPSEEK_BASE_URL"] != "http://127.0.0.1:12345" {
			t.Fatalf("unexpected dsh env: %v", em)
		}
		if _, ok := em["DSH_STALE"]; ok {
			t.Fatal("DSH_STALE not stripped")
		}
		if _, ok := em["DEEPSEEK_OLD"]; ok {
			t.Fatal("DEEPSEEK_OLD not stripped")
		}
		if err := plan.Prepare(); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(routePath)
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("route.yml mode = %v, err = %v", st, err)
		}
		raw, _ := os.ReadFile(routePath)
		if strings.Contains(string(raw), secret) {
			t.Fatal("secret leaked in route.yml")
		}
		rows := readRoute(t, routePath)
		for _, off := range []string{"session-title-llm", "session-log-deepseek", "plugin-package-inventory-deepseek"} {
			if rows[off]["disabled"] != true {
				t.Fatalf("%s not disabled: %#v", off, rows[off])
			}
		}
		mc := rows["agent-default-model"]["config"].(map[string]any)
		pc := rows["llm-deepseek"]["config"].(map[string]any)
		if mc["model"] != "dsh-model" || mc["reasoningEffort"] != "high" || mc["provider"] != "deepseek-official" {
			t.Fatalf("agent-default-model = %#v", mc)
		}
		if pc["baseURL"] != "http://127.0.0.1:12345" || pc["apiKeyEnv"] != "HB_MODEL_KEY" || pc["reasoningEffort"] != "high" {
			t.Fatalf("llm-deepseek = %#v", pc)
		}
	}
}

func TestDSHRejectsInvalidPatchesAndSettings(t *testing.T) {
	tmp := t.TempDir()
	rt := fakeRuntime(t, filepath.Join(tmp, "rt"))
	ext := filepath.Join(tmp, "outside.mjs")
	write(t, ext, "export default {}\n", 0o644)

	badPatches := []struct {
		name string
		body string
		link bool
		want string
	}{
		{"object", `{"insert":[]}`, false, "JSON list"},
		{"disable", `[{"disable":"llm-deepseek"}]`, false, "only insert"},
		{"extra_row_key", `[{"insert":[{"id":"hb-local-a","name":"./tool.mjs","extra":1}]}]`, false, "invalid plugin row"},
		{"bad_id", `[{"insert":[{"id":"llm-deepseek","name":"./tool.mjs"}]}]`, false, "hb-local-"},
		{"dup_id", `[{"insert":[{"id":"hb-local-a","name":"./tool.mjs"},{"id":"hb-local-a","name":"./tool.mjs"}]}]`, false, "unique"},
		{"traversal", `[{"insert":[{"id":"hb-local-a","name":"../outside.mjs"}]}]`, false, "./name.mjs"},
		{"absent", `[{"insert":[{"id":"hb-local-a","name":"./absent.mjs"}]}]`, false, "regular file"},
		{"bad_config", `[{"insert":[{"id":"hb-local-a","name":"./tool.mjs","config":null}]}]`, false, "object"},
		{"sym_plugin", `[{"insert":[{"id":"hb-local-a","name":"./sym.mjs"}]}]`, true, "regular file"},
	}
	for _, tc := range badPatches {
		h := filepath.Join(tmp, "h-"+tc.name)
		write(t, filepath.Join(h, "plugins/tool.mjs"), "export default {}\n", 0o644)
		if tc.link {
			os.Symlink(ext, filepath.Join(h, "plugins/sym.mjs"))
		}
		write(t, filepath.Join(h, "plugins/cordis.patch.json"), tc.body, 0o644)
		env := []string{"HB_PRODUCT_RUNTIME=" + rt, "HB_HARNESS=" + h, "HB_LOGS=" + filepath.Join(tmp, "l-"+tc.name), "HB_MODEL_URL=http://127.0.0.1:1"}
		_, err := Solver("dsh", mustFixed(t, "m", map[string]any{}), nil, env)
		wantError(t, err, tc.want)
	}
	// Symlink plugins/ directory.
	hSym := filepath.Join(tmp, "h-symdir")
	os.MkdirAll(hSym, 0o755)
	os.Symlink(tmp, filepath.Join(hSym, "plugins"))
	env := []string{"HB_PRODUCT_RUNTIME=" + rt, "HB_HARNESS=" + hSym, "HB_LOGS=" + filepath.Join(tmp, "l-sym"), "HB_MODEL_URL=http://127.0.0.1:1"}
	_, err := Solver("dsh", mustFixed(t, "m", map[string]any{}), nil, env)
	wantError(t, err, "must not be links")

	// Rejects args, unknown setting, unsupported effort.
	hOk := filepath.Join(tmp, "h-ok")
	os.MkdirAll(hOk, 0o755)
	okEnv := []string{"HB_PRODUCT_RUNTIME=" + rt, "HB_HARNESS=" + hOk, "HB_LOGS=" + tmp, "HB_MODEL_URL=http://127.0.0.1:1"}
	_, err = Solver("dsh", mustFixed(t, "m", map[string]any{}), []string{"--model", "x"}, okEnv)
	wantError(t, err, "no arguments")
	_, err = Solver("dsh", mustFixed(t, "m", map[string]any{"typo": "high"}), nil, okEnv)
	wantError(t, err, "unsupported DSH solver setting")
	_, err = Solver("dsh", mustFixed(t, "m", map[string]any{"reasoning_effort": "low"}), nil, okEnv)
	wantError(t, err, "unsupported DSH reasoning effort")
}

func TestDSHDeveloperPlans(t *testing.T) {
	tmp := t.TempDir()
	rt := fakeRuntime(t, filepath.Join(tmp, "rt"))
	home := filepath.Join(tmp, "home")
	brief := filepath.Join(tmp, "BRIEF.md")
	write(t, brief, "dsh brief\n", 0o600)
	fakeHarness := filepath.Join(tmp, "fake-harness")
	os.MkdirAll(filepath.Join(fakeHarness, "product"), 0o755)
	baseEnv := []string{
		"HOME=" + home,
		"HB_BRIEF=" + brief,
		"HB_MODEL_URL=http://127.0.0.1:23456",
		"HB_MODEL_KEY=dev-key",
		"HB_MODEL=dev-dsh",
		"HB_DEVELOPER_RUNTIME=" + rt,
		"HB_HARNESS=" + fakeHarness,
	}
	// Without HB_RESEARCHER: ignores HB_HARNESS/product, uses plain dsh, no plugin patch.
	plan, err := Develop("dsh", []string{"--effort", "max"}, baseEnv)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Argv[0] != filepath.Join(rt, "bin/dsh") || plan.Stdin != brief {
		t.Fatalf("argv0=%s stdin=%s", plan.Argv[0], plan.Stdin)
	}
	if strings.Count(strings.Join(plan.Argv, " "), "--patch") != 1 {
		t.Fatalf("expected 1 --patch, got %v", plan.Argv)
	}
	// With HB_RESEARCHER + plugins only + HB_DSH_STOCK -> dsh-from-snapshot with stock HB_HARNESS.
	researcher := filepath.Join(tmp, "researcher")
	write(t, filepath.Join(researcher, "plugins/r.mjs"), "export default {}\n", 0o644)
	patch := filepath.Join(researcher, "plugins/cordis.patch.json")
	write(t, patch, `[{"insert":[{"id":"hb-local-r","name":"./r.mjs"}]}]`, 0o644)
	stock := filepath.Join(tmp, "stock")
	os.MkdirAll(stock, 0o755)
	plan, err = Develop("dsh", nil, append(slices.Clone(baseEnv), "HB_RESEARCHER="+researcher, "HB_DSH_STOCK="+stock))
	if err != nil {
		t.Fatal(err)
	}
	if plan.Argv[0] != filepath.Join(rt, "bin/dsh-from-snapshot") {
		t.Fatalf("binary = %s", plan.Argv[0])
	}
	if !slices.Contains(plan.Argv, patch) || envMap(t, plan.Env)["HB_HARNESS"] != stock {
		t.Fatalf("expected patch and stock HB_HARNESS, got argv=%v", plan.Argv)
	}
	// With researcher/product -> prefers researcher over stock.
	os.MkdirAll(filepath.Join(researcher, "product"), 0o755)
	plan, err = Develop("dsh", nil, append(slices.Clone(baseEnv), "HB_RESEARCHER="+researcher, "HB_DSH_STOCK="+stock))
	if err != nil {
		t.Fatal(err)
	}
	if envMap(t, plan.Env)["HB_HARNESS"] != researcher {
		t.Fatalf("HB_HARNESS = %q, want %q", envMap(t, plan.Env)["HB_HARNESS"], researcher)
	}
	for _, bad := range [][]string{{"--model", "x"}, {"--effort", "low"}, {"--effort"}} {
		_, err := Develop("dsh", bad, baseEnv)
		wantError(t, err, "dsh developer supports")
	}
}
