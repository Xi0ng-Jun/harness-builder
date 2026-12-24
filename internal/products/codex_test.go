package products

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func parseCFlags(t *testing.T, args []string) map[string]any {
	t.Helper()
	out := map[string]any{}
	for i := 0; i < len(args); i++ {
		if args[i] != "-c" {
			continue
		}
		if i+1 >= len(args) {
			t.Fatalf("dangling -c in %v", args)
		}
		k, v, ok := strings.Cut(args[i+1], "=")
		if !ok {
			t.Fatalf("invalid -c value %q", args[i+1])
		}
		var val any
		if err := json.Unmarshal([]byte(v), &val); err != nil {
			t.Fatalf("invalid JSON in -c %s=%s: %v", k, v, err)
		}
		out[k] = val
		i++
	}
	return out
}

func TestCodexSolverAndHomeMerge(t *testing.T) {
	tmp := t.TempDir()
	rt := fakeRuntime(t, filepath.Join(tmp, "rt"))
	harness := filepath.Join(tmp, "harness")
	write(t, filepath.Join(harness, "codex-home/AGENTS.md"), "custom agents\n", 0o644)
	write(t, filepath.Join(harness, "codex-home/config.toml"), "model = \"hijack\"\n", 0o644)
	write(t, filepath.Join(harness, "codex-home/skills/tip.md"), "tip\n", 0o644)
	logs := filepath.Join(tmp, "logs")
	fixed := fixedFile(t, tmp, "gpt-5-codex", map[string]any{"reasoning_effort": "xhigh"})
	secret := "hb-codex-secret"
	env := []string{
		"PATH=/usr/bin:/bin",
		"HB_PRODUCT_RUNTIME=" + rt,
		"HB_PRODUCT_SETTINGS=" + fixed,
		"HB_HARNESS=" + harness,
		"HB_LOGS=" + logs,
		"HB_MODEL_URL=http://127.0.0.1:4321/",
		"HB_MODEL_KEY=" + secret,
		"CODEX_OLD=drop-me",
		"OPENAI_API_KEY=drop-openai",
	}
	plan, err := Launch("codex", nil, env)
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if plan.Argv[0] != filepath.Join(rt, "bin/codex") {
		t.Fatalf("binary = %s", plan.Argv[0])
	}
	args := plan.Argv[1:]
	if !slices.Equal(args[:4], []string{"exec", "--json", "--skip-git-repo-check", "--dangerously-bypass-approvals-and-sandbox"}) {
		t.Fatalf("unexpected prefix: %v", args[:4])
	}
	if args[len(args)-1] != "-" {
		t.Fatalf("last arg = %q, want -", args[len(args)-1])
	}
	if strings.Contains(strings.Join(args, " "), secret) {
		t.Fatal("secret leaked in argv")
	}
	cfg := parseCFlags(t, args)
	wantCfg := map[string]any{
		"model":                                   "gpt-5-codex",
		"model_provider":                          "hb",
		"model_providers.hb.name":                 "harness-builder model exit",
		"model_providers.hb.base_url":             "http://127.0.0.1:4321/v1",
		"model_providers.hb.env_key":              "HB_MODEL_KEY",
		"model_providers.hb.wire_api":             "responses",
		"model_providers.hb.requires_openai_auth": false,
		"model_providers.hb.supports_websockets":  false,
		"web_search":                              "disabled",
		"analytics.enabled":                       false,
		"otel.exporter":                           "none",
		"model_reasoning_effort":                  "xhigh",
	}
	for k, w := range wantCfg {
		if cfg[k] != w {
			t.Fatalf("override %s = %#v, want %#v", k, cfg[k], w)
		}
	}
	em := envMap(t, plan.Env)
	home := filepath.Join(logs, "codex-home")
	if em["CODEX_HOME"] != home || em["HB_MODEL_KEY"] != secret {
		t.Fatalf("unexpected CODEX_HOME/key")
	}
	if _, ok := em["CODEX_OLD"]; ok {
		t.Fatal("CODEX_OLD not stripped")
	}
	if _, ok := em["OPENAI_API_KEY"]; ok {
		t.Fatal("OPENAI_API_KEY not stripped")
	}
	if em["PATH"] != "/usr/bin:/bin:"+filepath.Join(rt, "bin") {
		t.Fatalf("PATH = %q", em["PATH"])
	}
	if err := plan.Prepare(); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(home, "AGENTS.md")); err != nil || string(data) != "custom agents\n" {
		t.Fatalf("AGENTS.md = %q, err = %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(home, "skills/tip.md")); err != nil || string(data) != "tip\n" {
		t.Fatalf("skills/tip.md = %q, err = %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(home, "auth.json")); err == nil {
		t.Fatal("auth.json should not exist")
	}
}

func TestCodexRejectsAuthJSONAndSymlinks(t *testing.T) {
	tmp := t.TempDir()
	rt := fakeRuntime(t, filepath.Join(tmp, "rt"))
	extFile := filepath.Join(tmp, "secret.txt")
	write(t, extFile, "SECRET_DATA\n", 0o600)
	extDir := filepath.Join(tmp, "ext_skills")
	write(t, filepath.Join(extDir, "leak.md"), "leak\n", 0o644)

	cases := []struct {
		name  string
		setup func(h string)
		want  string
	}{
		{"auth_file", func(h string) { write(t, filepath.Join(h, "codex-home/auth.json"), "{}", 0o600) }, "auth.json"},
		{"auth_symlink", func(h string) {
			os.MkdirAll(filepath.Join(h, "codex-home"), 0o755)
			os.Symlink(extFile, filepath.Join(h, "codex-home/auth.json"))
		}, "auth.json"},
		{"root_symlink", func(h string) {
			os.MkdirAll(h, 0o755)
			os.Symlink(extDir, filepath.Join(h, "codex-home"))
		}, "symbolic link"},
		{"not_dir", func(h string) { write(t, filepath.Join(h, "codex-home"), "file", 0o644) }, "directory"},
		{"inner_file_symlink", func(h string) {
			write(t, filepath.Join(h, "codex-home/config.toml"), "# safe\n", 0o644)
			os.Symlink(extFile, filepath.Join(h, "codex-home/AGENTS.md"))
		}, "symbolic link"},
		{"inner_dir_symlink", func(h string) {
			write(t, filepath.Join(h, "codex-home/config.toml"), "# safe\n", 0o644)
			os.Symlink(extDir, filepath.Join(h, "codex-home/skills"))
		}, "symbolic link"},
		{"dangling_symlink", func(h string) {
			write(t, filepath.Join(h, "codex-home/config.toml"), "# safe\n", 0o644)
			os.Symlink(filepath.Join(tmp, "nonexistent"), filepath.Join(h, "codex-home/broken"))
		}, "symbolic link"},
	}
	for _, tc := range cases {
		h := filepath.Join(tmp, "h-"+tc.name)
		logs := filepath.Join(tmp, "logs-"+tc.name)
		tc.setup(h)
		env := []string{
			"HB_PRODUCT_RUNTIME=" + rt,
			"HB_HARNESS=" + h,
			"HB_LOGS=" + logs,
			"HB_MODEL_URL=http://127.0.0.1:1",
			"HB_MODEL_KEY=secret-k",
		}
		_, err := Solver("codex", mustFixed(t, "m", map[string]any{}), nil, env)
		wantError(t, err, tc.want)
		if strings.Contains(err.Error(), "secret-k") {
			t.Fatalf("%s leaked key: %v", tc.name, err)
		}
		if _, statErr := os.Stat(filepath.Join(logs, "codex-home")); statErr == nil {
			t.Fatalf("%s should not create codex-home", tc.name)
		}
	}
}

func TestCodexDeveloperAndInvalidArgs(t *testing.T) {
	tmp := t.TempDir()
	rt := fakeRuntime(t, filepath.Join(tmp, "rt"))
	ws := filepath.Join(tmp, "ws")
	home := filepath.Join(ws, ".home")
	brief := filepath.Join(tmp, "BRIEF.md")
	write(t, brief, "codex brief\n", 0o600)

	// Invalid solver args & settings.
	sEnv := []string{"HB_PRODUCT_RUNTIME=" + rt, "HB_HARNESS=" + tmp, "HB_LOGS=" + tmp, "HB_MODEL_URL=http://127.0.0.1:1", "HB_MODEL_KEY=k"}
	wantError(t, func() error {
		_, e := Solver("codex", mustFixed(t, "m", map[string]any{}), []string{"--model", "x"}, sEnv)
		return e
	}(), "no arguments")
	wantError(t, func() error {
		_, e := Solver("codex", mustFixed(t, "m", map[string]any{"typo": "high"}), nil, sEnv)
		return e
	}(), "unsupported Codex solver setting")
	wantError(t, func() error {
		_, e := Solver("codex", mustFixed(t, "m", map[string]any{"reasoning_effort": "max"}), nil, sEnv)
		return e
	}(), "unsupported Codex reasoning effort")

	// Developer with HOME and fallback to HB_WORKSPACE, plus empty PATH.
	for _, tc := range []struct {
		useHome bool
		argv    []string
		effort  any
	}{
		{true, nil, nil},
		{false, []string{"--effort", "high"}, "high"},
	} {
		env := []string{
			"HB_BRIEF=" + brief,
			"HB_WORKSPACE=" + ws,
			"HB_MODEL_URL=http://127.0.0.1:23456",
			"HB_MODEL_KEY=dev-key",
			"HB_MODEL=dev-codex",
			"HB_DEVELOPER_RUNTIME=" + rt,
			"CODEX_STALE=drop",
			"OPENAI_API_KEY=drop",
		}
		wantHome := filepath.Join(ws, ".codex")
		if tc.useHome {
			env = append(env, "HOME="+home)
			wantHome = filepath.Join(home, ".codex")
		}
		plan, err := Develop("codex", tc.argv, env)
		if err != nil {
			t.Fatalf("Develop(useHome=%v): %v", tc.useHome, err)
		}
		cfg := parseCFlags(t, plan.Argv[1:])
		if cfg["model"] != "dev-codex" || cfg["model_providers.hb.wire_api"] != "responses" || cfg["model_reasoning_effort"] != tc.effort {
			t.Fatalf("unexpected cfg: %#v", cfg)
		}
		em := envMap(t, plan.Env)
		if em["CODEX_HOME"] != wantHome || em["PATH"] != filepath.Join(rt, "bin") {
			t.Fatalf("CODEX_HOME=%q PATH=%q", em["CODEX_HOME"], em["PATH"])
		}
		if plan.Stdin != brief {
			t.Fatalf("Stdin = %q", plan.Stdin)
		}
	}
	for _, bad := range [][]string{{"--model", "x"}, {"--effort", "max"}, {"--effort"}} {
		_, err := Develop("codex", bad, nil)
		wantError(t, err, "codex developer supports")
	}
}

func TestCodexDeveloperResearcherHome(t *testing.T) {
	tmp := t.TempDir()
	rt := fakeRuntime(t, filepath.Join(tmp, "rt"))
	home := filepath.Join(tmp, "home")
	brief := filepath.Join(tmp, "BRIEF.md")
	write(t, brief, "codex brief\n", 0o600)
	researcher := filepath.Join(tmp, "researcher")
	write(t, filepath.Join(researcher, "codex-home/AGENTS.md"), "researcher agents\n", 0o644)
	write(t, filepath.Join(researcher, "codex-home/skills/tip.md"), "researcher tip\n", 0o644)
	env := []string{
		"HOME=" + home,
		"HB_BRIEF=" + brief,
		"HB_MODEL_URL=http://127.0.0.1:23456",
		"HB_MODEL_KEY=dev-key",
		"HB_MODEL=dev-codex",
		"HB_DEVELOPER_RUNTIME=" + rt,
		"HB_RESEARCHER=" + researcher,
	}
	plan, err := Develop("codex", nil, env)
	if err != nil {
		t.Fatalf("Develop: %v", err)
	}
	if err := plan.Prepare(); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	target := filepath.Join(home, ".codex")
	if raw, err := os.ReadFile(filepath.Join(target, "AGENTS.md")); err != nil || string(raw) != "researcher agents\n" {
		t.Fatalf("AGENTS.md = %q err=%v", raw, err)
	}
	if raw, err := os.ReadFile(filepath.Join(target, "skills/tip.md")); err != nil || string(raw) != "researcher tip\n" {
		t.Fatalf("skill = %q err=%v", raw, err)
	}
	write(t, filepath.Join(researcher, "codex-home/auth.json"), "{}", 0o600)
	if _, err := Develop("codex", nil, env); err == nil || !strings.Contains(err.Error(), "auth.json") {
		t.Fatalf("expected auth.json refusal, got %v", err)
	}
}
