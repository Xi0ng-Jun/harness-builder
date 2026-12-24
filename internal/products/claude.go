package products

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// claudeOurs are the arguments the launcher sets; the harness's are dropped.
var claudeOurs = []string{"--model", "--effort", "--permission-mode", "--output-format", "--input-format",
	"--fallback-model"}

// claudeModelSlots is every place Claude Code takes a model name from, so that
// background and sub-agent calls use the one model the run is allowed.
var claudeModelSlots = []string{"ANTHROPIC_MODEL", "ANTHROPIC_SMALL_FAST_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL",
	"ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL",
	"CLAUDE_CODE_SUBAGENT_MODEL", "CLAUDE_CODE_AUTO_MODE_MODEL",
	"CLAUDE_CODE_BG_CLASSIFIER_MODEL"}

var claudeFixedEnv = map[string]string{"DISABLE_NON_ESSENTIAL_MODEL_CALLS": "1",
	"CLAUDE_CODE_TWO_STAGE_CLASSIFIER": "false", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
	"API_TIMEOUT_MS": "3000000", "IS_SANDBOX": "1"} // IS_SANDBOX: lets root run without permission prompts

var claudeEfforts = []string{"low", "medium", "high", "max"}

// claudeArguments is the harness's arguments without the ones that are ours, then ours.
func claudeArguments(argv []string, model, effort string) []string {
	kept, skip := []string{}, false
	for _, arg := range argv {
		switch {
		case skip:
			skip = false
		case slices.Contains(claudeOurs, arg):
			skip = true
		case !hasOursPrefix(arg):
			kept = append(kept, arg)
		}
	}
	kept = append(kept, "--print", "--verbose", "--output-format", "stream-json", "--model", model,
		"--permission-mode", "bypassPermissions")
	if effort != "" {
		kept = append(kept, "--effort", effort)
	}
	return kept
}

func hasOursPrefix(arg string) bool {
	for _, name := range claudeOurs {
		if strings.HasPrefix(arg, name+"=") {
			return true
		}
	}
	return false
}

// claudeEnvironment points Claude Code at the gateway with the one model.
func claudeEnvironment(e environ, model, sessions string) (environ, error) {
	if err := e.require("HB_MODEL_URL", "HB_MODEL_KEY"); err != nil {
		return nil, err
	}
	out := e.clone()
	delete(out, "ANTHROPIC_AUTH_TOKEN")
	delete(out, "CLAUDE_CODE_EFFORT_LEVEL")
	for _, slot := range claudeModelSlots {
		out[slot] = model
	}
	for k, v := range claudeFixedEnv {
		out[k] = v
	}
	out["ANTHROPIC_BASE_URL"] = e["HB_MODEL_URL"]
	out["ANTHROPIC_API_KEY"] = e["HB_MODEL_KEY"]
	out["CLAUDE_CONFIG_DIR"] = sessions
	return out, nil
}

func claudeSolver(f Fixed, runtime string, args []string, e environ) (Plan, error) {
	if err := f.checkKeys("Claude Code", "reasoning_effort", "max_output_tokens"); err != nil {
		return Plan{}, err
	}
	effort, err := f.effort("Claude Code", claudeEfforts...)
	if err != nil {
		return Plan{}, err
	}
	limit, err := f.maxOutputTokens()
	if err != nil {
		return Plan{}, err
	}
	logs, err := logsDir(e)
	if err != nil {
		return Plan{}, err
	}
	sessions := filepath.Join(logs, "claude-config")
	env, err := claudeEnvironment(e, f.Model, sessions)
	if err != nil {
		return Plan{}, err
	}
	if effort != "" {
		env["CLAUDE_CODE_EFFORT_LEVEL"] = effort
	}
	delete(env, "CLAUDE_CODE_MAX_OUTPUT_TOKENS")
	if limit != "" {
		env["CLAUDE_CODE_MAX_OUTPUT_TOKENS"] = limit
	}
	binary := program(runtime, "claude")
	return Plan{Argv: append([]string{binary}, claudeArguments(args, f.Model, effort)...), Env: env.list(),
		Dirs: []string{sessions}}, nil
}

func parseClaudeDeveloperEffort(argv []string) (string, error) {
	effort := ""
	seen := false
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--effort" {
			if i+1 >= len(argv) {
				return "", errors.New("claude-code developer: --effort requires a value")
			}
			val := argv[i+1]
			i++
			if val == "" || strings.HasPrefix(val, "-") || !slices.Contains(claudeEfforts, val) {
				return "", errors.New("claude-code developer: unsupported --effort value; expected low, medium, high or max")
			}
			if seen {
				return "", errors.New("claude-code developer: duplicate or conflicting --effort")
			}
			effort, seen = val, true
			continue
		}
		if val, ok := strings.CutPrefix(arg, "--effort="); ok {
			if val == "" || !slices.Contains(claudeEfforts, val) {
				return "", errors.New("claude-code developer: unsupported --effort value; expected low, medium, high or max")
			}
			if seen {
				return "", errors.New("claude-code developer: duplicate or conflicting --effort")
			}
			effort, seen = val, true
			continue
		}
		if slices.Contains(claudeOurs, arg) {
			i++
		}
	}
	return effort, nil
}

// claudeResearcherOverlay applies a researcher revision to a Claude Code
// developer: .claude/ and skills/ are merged into the config dir, CLAUDE.md is
// appended to the system prompt and settings.json is passed to --settings.
func claudeResearcherOverlay(researcher, config string, argv []string) ([]string, []Tree, error) {
	info, err := os.Stat(researcher)
	if err != nil || !info.IsDir() || isLink(researcher) {
		return nil, nil, errors.New("researcher folder must be a real directory")
	}
	trees := []Tree{}
	if src := filepath.Join(researcher, ".claude"); lexists(src) {
		if isLink(src) || !isDir(src) {
			return nil, nil, errors.New("researcher .claude must be a directory")
		}
		if err := checkTree(src); err != nil {
			return nil, nil, errors.New("researcher .claude " + err.Error())
		}
		trees = append(trees, Tree{From: src, To: config})
	}
	if src := filepath.Join(researcher, "skills"); lexists(src) {
		if isLink(src) || !isDir(src) {
			return nil, nil, errors.New("researcher skills must be a directory")
		}
		if err := checkTree(src); err != nil {
			return nil, nil, errors.New("researcher skills " + err.Error())
		}
		trees = append(trees, Tree{From: src, To: filepath.Join(config, "skills")})
	}
	if prompt := filepath.Join(researcher, "CLAUDE.md"); lexists(prompt) {
		info, err := os.Lstat(prompt)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, nil, errors.New("researcher CLAUDE.md must be an ordinary file")
		}
		raw, err := os.ReadFile(prompt)
		if err != nil {
			return nil, nil, err
		}
		if len(raw) > 0 {
			argv = append(argv, "--append-system-prompt", string(raw))
		}
	}
	if settings := filepath.Join(researcher, "settings.json"); lexists(settings) {
		info, err := os.Lstat(settings)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, nil, errors.New("researcher settings.json must be an ordinary file")
		}
		argv = append(argv, "--settings", settings)
	}
	return argv, trees, nil
}

func claudeDeveloper(args []string, e environ) (Plan, error) {
	effort, err := parseClaudeDeveloperEffort(args)
	if err != nil {
		return Plan{}, err
	}
	if err := e.require("HB_MODEL", "HOME", "HB_BRIEF"); err != nil {
		return Plan{}, err
	}
	runtime, err := absEnv(e, "HB_DEVELOPER_RUNTIME")
	if err != nil {
		return Plan{}, err
	}
	model := e["HB_MODEL"]
	sessions := filepath.Join(e["HOME"], ".claude")
	env, err := claudeEnvironment(e, model, sessions)
	if err != nil {
		return Plan{}, err
	}
	if effort != "" {
		env["CLAUDE_CODE_EFFORT_LEVEL"] = effort
	}
	binary := program(runtime, "claude")
	argv := append([]string{binary}, claudeArguments(args, model, effort)...)
	var trees []Tree
	if researcher, ok := e["HB_RESEARCHER"]; ok && researcher != "" {
		argv, trees, err = claudeResearcherOverlay(researcher, sessions, argv)
		if err != nil {
			return Plan{}, err
		}
	}
	return Plan{Argv: argv, Env: env.list(), Stdin: e["HB_BRIEF"], Dirs: []string{sessions}, Trees: trees}, nil
}
