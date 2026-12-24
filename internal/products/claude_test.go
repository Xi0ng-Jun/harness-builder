package products

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestClaudeSolverLaunchAndFiltering(t *testing.T) {
	tmp := t.TempDir()
	rt := fakeRuntime(t, filepath.Join(tmp, "rt"))
	logs := filepath.Join(tmp, "logs")
	fixed := fixedFile(t, tmp, "unit-model", map[string]any{
		"reasoning_effort":  "high",
		"max_output_tokens": "2048",
	})
	secret := "sk-claude-super-secret"
	env := []string{
		"PATH=/usr/bin:/bin",
		"HB_PRODUCT_RUNTIME=" + rt,
		"HB_PRODUCT_SETTINGS=" + fixed,
		"HB_LOGS=" + logs,
		"HB_MODEL_URL=http://127.0.0.1:12345",
		"HB_MODEL_KEY=" + secret,
		"HB_MODEL=ignore-me",
		"HARNESS_OWN=kept",
		"ANTHROPIC_MODEL=another-model",
		"ANTHROPIC_AUTH_TOKEN=not-the-run-key",
		"CLAUDE_CODE_MAX_OUTPUT_TOKENS=999999",
	}
	argv := []string{
		"--model", "bad-model",
		"--effort=low",
		"--fallback-model", "fb-model",
		"--input-format=stream-json",
		"--append-system-prompt", "from the harness",
		"--permission-mode", "plan",
		"--output-format=text",
		"--settings", "/tmp/s.json",
	}
	plan, err := Launch("claude-code", argv, env)
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if plan.Argv[0] != filepath.Join(rt, "bin/claude") {
		t.Fatalf("binary = %s", plan.Argv[0])
	}
	args := plan.Argv[1:]
	for _, banned := range []string{"bad-model", "low", "fb-model", "plan", "text", "stream-json=x", secret} {
		if slices.Contains(args, banned) {
			t.Fatalf("banned arg %q present in %v", banned, args)
		}
	}
	if value(t, args, "--model") != "unit-model" ||
		value(t, args, "--effort") != "high" ||
		value(t, args, "--permission-mode") != "bypassPermissions" ||
		value(t, args, "--output-format") != "stream-json" ||
		value(t, args, "--append-system-prompt") != "from the harness" ||
		value(t, args, "--settings") != "/tmp/s.json" {
		t.Fatalf("unexpected args: %v", args)
	}
	if !slices.Contains(args, "--print") || !slices.Contains(args, "--verbose") {
		t.Fatalf("missing --print/--verbose in %v", args)
	}
	em := envMap(t, plan.Env)
	for _, slot := range claudeModelSlots {
		if em[slot] != "unit-model" {
			t.Fatalf("slot %s = %q, want unit-model", slot, em[slot])
		}
	}
	for k, v := range claudeFixedEnv {
		if em[k] != v {
			t.Fatalf("fixed env %s = %q, want %q", k, em[k], v)
		}
	}
	if _, leaked := em["ANTHROPIC_AUTH_TOKEN"]; leaked {
		t.Fatal("ANTHROPIC_AUTH_TOKEN must be stripped")
	}
	if em["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:12345" || em["ANTHROPIC_API_KEY"] != secret {
		t.Fatalf("unexpected gateway env")
	}
	wantDir := filepath.Join(logs, "claude-config")
	if em["CLAUDE_CONFIG_DIR"] != wantDir || !slices.Equal(plan.Dirs, []string{wantDir}) {
		t.Fatalf("config dir = %q, dirs = %v", em["CLAUDE_CONFIG_DIR"], plan.Dirs)
	}
	if em["CLAUDE_CODE_EFFORT_LEVEL"] != "high" || em["CLAUDE_CODE_MAX_OUTPUT_TOKENS"] != "2048" {
		t.Fatalf("effort=%q max_tokens=%q", em["CLAUDE_CODE_EFFORT_LEVEL"], em["CLAUDE_CODE_MAX_OUTPUT_TOKENS"])
	}
	if em["HARNESS_OWN"] != "kept" {
		t.Fatalf("HARNESS_OWN lost: %q", em["HARNESS_OWN"])
	}
}

func TestClaudeSolverSettingsAndErrors(t *testing.T) {
	tmp := t.TempDir()
	rt := fakeRuntime(t, filepath.Join(tmp, "rt"))
	secret := "sk-never-leak-claude"
	baseEnv := []string{
		"HB_PRODUCT_RUNTIME=" + rt,
		"HB_LOGS=" + filepath.Join(tmp, "logs"),
		"HB_MODEL_URL=http://127.0.0.1:1",
		"HB_MODEL_KEY=" + secret,
	}
	// Absent effort and integer max_output_tokens.
	plan, err := Solver("claude-code", mustFixed(t, "m", map[string]any{"max_output_tokens": 512}), nil, baseEnv)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(plan.Argv, "--effort") {
		t.Fatalf("unexpected --effort in %v", plan.Argv)
	}
	em := envMap(t, plan.Env)
	if em["CLAUDE_CODE_MAX_OUTPUT_TOKENS"] != "512" {
		t.Fatalf("got %q", em["CLAUDE_CODE_MAX_OUTPUT_TOKENS"])
	}
	if _, ok := em["CLAUDE_CODE_EFFORT_LEVEL"]; ok {
		t.Fatal("unexpected CLAUDE_CODE_EFFORT_LEVEL")
	}

	// Invalid settings never leak secrets.
	cases := []struct {
		name     string
		settings map[string]any
		want     string
	}{
		{"unknown", map[string]any{"typo": "high"}, "unsupported Claude Code solver setting"},
		{"effort", map[string]any{"reasoning_effort": "xhigh"}, "unsupported Claude Code reasoning effort"},
		{"zero", map[string]any{"max_output_tokens": 0}, "positive max_output_tokens"},
		{"neg", map[string]any{"max_output_tokens": "-5"}, "positive max_output_tokens"},
		{"float", map[string]any{"max_output_tokens": 1.5}, "positive max_output_tokens"},
		{"bool", map[string]any{"max_output_tokens": true}, "positive max_output_tokens"},
		{"text", map[string]any{"max_output_tokens": "abc"}, "positive max_output_tokens"},
	}
	for _, tc := range cases {
		_, err := Solver("claude-code", mustFixed(t, "m", tc.settings), nil, baseEnv)
		wantError(t, err, tc.want)
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("%s leaked secret: %v", tc.name, err)
		}
	}

	// Missing env and relative paths.
	_, err = Launch("claude-code", nil, []string{"HB_PRODUCT_SETTINGS=rel.json", "HB_PRODUCT_RUNTIME=" + rt})
	wantError(t, err, "absolute path")
	_, err = Launch("claude-code", nil, []string{"HB_PRODUCT_SETTINGS=" + filepath.Join(tmp, "missing.json"), "HB_PRODUCT_RUNTIME=" + rt})
	wantError(t, err, "cannot read")
	_, err = Solver("claude-code", mustFixed(t, "m", map[string]any{}), nil, []string{"HB_PRODUCT_RUNTIME=rel"})
	wantError(t, err, "absolute path")
	_, err = Solver("claude-code", mustFixed(t, "m", map[string]any{}), nil, []string{"HB_PRODUCT_RUNTIME=" + rt})
	wantError(t, err, "missing HB_LOGS")
}

func TestClaudeDeveloperPlan(t *testing.T) {
	tmp := t.TempDir()
	rt := fakeRuntime(t, filepath.Join(tmp, "rt"))
	home := filepath.Join(tmp, "home")
	brief := filepath.Join(tmp, "BRIEF.md")
	write(t, brief, "developer brief\n", 0o600)
	env := []string{
		"HOME=" + home,
		"HB_BRIEF=" + brief,
		"HB_MODEL_URL=http://127.0.0.1:23456",
		"HB_MODEL_KEY=dev-key",
		"HB_MODEL=dev-model",
		"HB_DEVELOPER_RUNTIME=" + rt,
		"ANTHROPIC_AUTH_TOKEN=leaked",
		"ANTHROPIC_MODEL=bad",
	}
	plan, err := Develop("claude-code", []string{"--model", "bad-model", "--effort", "low", "--debug"}, env)
	if err != nil {
		t.Fatalf("Develop: %v", err)
	}
	if plan.Argv[0] != filepath.Join(rt, "bin/claude") {
		t.Fatalf("binary = %s", plan.Argv[0])
	}
	if plan.Stdin != brief {
		t.Fatalf("Stdin = %q, want %q", plan.Stdin, brief)
	}
	wantTail := []string{"--debug", "--print", "--verbose", "--output-format", "stream-json", "--model", "dev-model", "--permission-mode", "bypassPermissions", "--effort", "low"}
	if !slices.Equal(plan.Argv[1:], wantTail) {
		t.Fatalf("args = %v, want %v", plan.Argv[1:], wantTail)
	}
	em := envMap(t, plan.Env)
	if em["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:23456" || em["ANTHROPIC_API_KEY"] != "dev-key" || em["ANTHROPIC_MODEL"] != "dev-model" || em["CLAUDE_CODE_EFFORT_LEVEL"] != "low" {
		t.Fatalf("unexpected dev env: %v", em)
	}
	if _, ok := em["ANTHROPIC_AUTH_TOKEN"]; ok {
		t.Fatal("ANTHROPIC_AUTH_TOKEN leaked")
	}
	// Effort table: unset, =form, space form, missing, empty, invalid, duplicate, conflicting, inherited env.
	for _, tc := range []struct {
		name      string
		args      []string
		extraEnv  []string
		wantEff   string
		wantError string
	}{
		{"unset", []string{"--debug"}, []string{"CLAUDE_CODE_EFFORT_LEVEL=high"}, "", ""},
		{"space_max", []string{"--effort", "max", "--debug"}, []string{"CLAUDE_CODE_EFFORT_LEVEL=low"}, "max", ""},
		{"eq_medium", []string{"--effort=medium"}, nil, "medium", ""},
		{"missing_val", []string{"--effort"}, nil, "", "requires a value"},
		{"flag_as_val", []string{"--effort", "--debug"}, nil, "", "unsupported --effort"},
		{"empty_eq", []string{"--effort="}, nil, "", "unsupported --effort"},
		{"typo", []string{"--effort", "typo"}, nil, "", "unsupported --effort"},
		{"dup_same", []string{"--effort", "max", "--effort=max"}, nil, "", "duplicate"},
		{"conflict", []string{"--effort", "low", "--effort", "max"}, nil, "", "duplicate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Develop("claude-code", tc.args, append(slices.Clone(tc.extraEnv), env...))
			if tc.wantError != "" {
				wantError(t, err, tc.wantError)
				return
			}
			if err != nil {
				t.Fatalf("Develop(%v): %v", tc.args, err)
			}
			m := envMap(t, p.Env)
			if tc.wantEff == "" {
				if slices.Contains(p.Argv, "--effort") {
					t.Fatalf("unexpected --effort in %v", p.Argv)
				}
				if _, ok := m["CLAUDE_CODE_EFFORT_LEVEL"]; ok {
					t.Fatalf("inherited CLAUDE_CODE_EFFORT_LEVEL leaked: %q", m["CLAUDE_CODE_EFFORT_LEVEL"])
				}
			} else {
				if count := 0; func() int {
					for _, a := range p.Argv {
						if a == "--effort" || strings.HasPrefix(a, "--effort=") {
							count++
						}
					}
					return count
				}() != 1 || value(t, p.Argv[1:], "--effort") != tc.wantEff {
					t.Fatalf("argv = %v, want single --effort %s", p.Argv, tc.wantEff)
				}
				if m["CLAUDE_CODE_EFFORT_LEVEL"] != tc.wantEff {
					t.Fatalf("CLAUDE_CODE_EFFORT_LEVEL = %q, want %q", m["CLAUDE_CODE_EFFORT_LEVEL"], tc.wantEff)
				}
			}
		})
	}
	wantDir := filepath.Join(home, ".claude")
	if em["CLAUDE_CONFIG_DIR"] != wantDir || !slices.Equal(plan.Dirs, []string{wantDir}) {
		t.Fatalf("CLAUDE_CONFIG_DIR = %q, Dirs = %v", em["CLAUDE_CONFIG_DIR"], plan.Dirs)
	}
	_, err = Develop("claude-code", nil, []string{"HOME=" + home, "HB_MODEL=m"})
	wantError(t, err, "missing HB_BRIEF")
	_, err = Develop("claude-code", nil, []string{"HOME=" + home, "HB_MODEL=m", "HB_BRIEF=" + brief, "HB_DEVELOPER_RUNTIME=rel"})
	wantError(t, err, "absolute path")
	_, err = Develop("unknown", nil, env)
	wantError(t, err, "unknown product")
	if err := Exec(Plan{}); err == nil {
		t.Fatal("Exec empty plan should fail")
	}
	if _, err := os.Stat(wantDir); err == nil {
		t.Fatal("Develop should be side-effect free")
	}
}

func TestClaudeDeveloperResearcherOverlay(t *testing.T) {
	tmp := t.TempDir()
	rt := fakeRuntime(t, filepath.Join(tmp, "rt"))
	home := filepath.Join(tmp, "home")
	brief := filepath.Join(tmp, "BRIEF.md")
	write(t, brief, "brief\n", 0o600)
	researcher := filepath.Join(tmp, "researcher")
	write(t, filepath.Join(researcher, ".claude/commands/check.md"), "command\n", 0o644)
	write(t, filepath.Join(researcher, "skills/review/SKILL.md"), "skill\n", 0o644)
	write(t, filepath.Join(researcher, "CLAUDE.md"), "researcher claude prompt\n", 0o644)
	write(t, filepath.Join(researcher, "settings.json"), `{"hooks":{}}`+"\n", 0o644)
	env := []string{
		"HOME=" + home,
		"HB_BRIEF=" + brief,
		"HB_MODEL_URL=http://127.0.0.1:23456",
		"HB_MODEL_KEY=dev-key",
		"HB_MODEL=dev-model",
		"HB_DEVELOPER_RUNTIME=" + rt,
		"HB_RESEARCHER=" + researcher,
	}
	plan, err := Develop("claude-code", nil, env)
	if err != nil {
		t.Fatalf("Develop: %v", err)
	}
	if got := value(t, plan.Argv[1:], "--append-system-prompt"); got != "researcher claude prompt\n" {
		t.Fatalf("append-system-prompt = %q", got)
	}
	if got := value(t, plan.Argv[1:], "--settings"); got != filepath.Join(researcher, "settings.json") {
		t.Fatalf("--settings = %q", got)
	}
	if err := plan.Prepare(); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	config := filepath.Join(home, ".claude")
	if raw, err := os.ReadFile(filepath.Join(config, "commands/check.md")); err != nil || string(raw) != "command\n" {
		t.Fatalf("merged .claude file = %q err=%v", raw, err)
	}
	if raw, err := os.ReadFile(filepath.Join(config, "skills/review/SKILL.md")); err != nil || string(raw) != "skill\n" {
		t.Fatalf("merged skill = %q err=%v", raw, err)
	}
	// A symlink in the researcher folder is refused before execution.
	if err := os.Symlink(filepath.Join(tmp, "elsewhere"), filepath.Join(researcher, ".claude/link")); err != nil {
		t.Fatal(err)
	}
	if _, err := Develop("claude-code", nil, env); err == nil {
		t.Fatal("accepted symlink in .claude")
	}
}
