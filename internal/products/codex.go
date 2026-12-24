package products

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
)

const codexProvider = "hb"

var codexEfforts = []string{"low", "medium", "high", "xhigh"}

// codexOverrides are the -c key=value flags locking Codex to the gateway
// model, the provider (Responses API) and effort, with web search off.
func codexOverrides(base, model, effort string) []string {
	p := "model_providers." + codexProvider + "."
	pairs := []kv{
		{"model", model},
		{"model_provider", codexProvider},
		{p + "name", "harness-builder model exit"},
		{p + "base_url", strings.TrimRight(base, "/") + "/v1"},
		{p + "env_key", "HB_MODEL_KEY"},
		{p + "wire_api", "responses"},
		{p + "requires_openai_auth", false},
		{p + "supports_websockets", false},
		{"web_search", "disabled"},
		{"analytics.enabled", false},
		{"otel.exporter", "none"},
	}
	if effort != "" {
		pairs = append(pairs, kv{"model_reasoning_effort", effort})
	}
	args := []string{}
	for _, pair := range pairs {
		args = append(args, "-c", pair.key+"="+pyDumps(pair.value))
	}
	return args
}

// codexEnvironment strips inherited CODEX_/OPENAI_ variables, appends the
// runtime's bin to PATH and sets CODEX_HOME.
func codexEnvironment(e environ, home, runtime string) environ {
	out := e.clone()
	out.dropPrefixes("CODEX_", "OPENAI_")
	bin := strings.TrimRight(runtime, "/") + "/bin"
	if path := out["PATH"]; path != "" {
		out["PATH"] = path + ":" + bin
	} else {
		out["PATH"] = bin
	}
	out["CODEX_HOME"] = home
	return out
}

func codexCommand(runtime string, config []string) []string {
	argv := []string{program(runtime, "codex"), "exec", "--json", "--skip-git-repo-check",
		"--dangerously-bypass-approvals-and-sandbox"}
	argv = append(argv, config...)
	return append(argv, "-")
}

// checkCodexHome validates one codex-home folder.
func checkCodexHome(src string) (string, error) {
	if isLink(src) {
		return "", errors.New("codex-home must not be a symbolic link")
	}
	if !lexists(src) {
		return "", nil
	}
	if !isDir(src) {
		return "", errors.New("codex-home must be a directory")
	}
	if lexists(filepath.Join(src, "auth.json")) {
		return "", errors.New("codex-home must not contain auth.json")
	}
	if err := checkTree(src); err != nil {
		return "", errors.New("codex-home " + err.Error())
	}
	return src, nil
}

// codexHomeSource validates harness/codex-home and returns it, or "" when the
// harness has none.
func codexHomeSource(harness string) (string, error) {
	return checkCodexHome(filepath.Join(harness, "codex-home"))
}

func codexSolver(f Fixed, runtime string, args []string, e environ) (Plan, error) {
	if len(args) > 0 {
		return Plan{}, errors.New("the Codex launcher takes the task on stdin and no arguments")
	}
	if err := f.checkKeys("Codex", "reasoning_effort"); err != nil {
		return Plan{}, err
	}
	effort, err := f.effort("Codex", codexEfforts...)
	if err != nil {
		return Plan{}, err
	}
	if err := e.require("HB_MODEL_URL", "HB_MODEL_KEY"); err != nil {
		return Plan{}, err
	}
	harness, err := harnessDir(e)
	if err != nil {
		return Plan{}, err
	}
	logs, err := logsDir(e)
	if err != nil {
		return Plan{}, err
	}
	home := filepath.Join(logs, "codex-home")
	src, err := codexHomeSource(harness)
	if err != nil {
		return Plan{}, err
	}
	plan := Plan{Argv: codexCommand(runtime, codexOverrides(e["HB_MODEL_URL"], f.Model, effort)),
		Env: codexEnvironment(e, home, runtime).list(), Dirs: []string{home}}
	if src != "" {
		plan.Trees = []Tree{{From: src, To: home}}
	}
	return plan, nil
}

func codexDeveloper(args []string, e environ) (Plan, error) {
	effort := ""
	switch {
	case len(args) == 0:
	case len(args) == 2 && args[0] == "--effort" && slices.Contains(codexEfforts, args[1]):
		effort = args[1]
	default:
		return Plan{}, errors.New("codex developer supports only no arguments or --effort low|medium|high|xhigh")
	}
	if err := e.require("HB_MODEL_URL", "HB_MODEL", "HB_MODEL_KEY"); err != nil {
		return Plan{}, err
	}
	root := e["HOME"]
	if root == "" {
		if err := e.require("HB_WORKSPACE"); err != nil {
			return Plan{}, err
		}
		root = e["HB_WORKSPACE"]
	}
	home := filepath.Join(root, ".codex")
	if err := e.require("HB_BRIEF"); err != nil {
		return Plan{}, err
	}
	runtime, err := absEnv(e, "HB_DEVELOPER_RUNTIME")
	if err != nil {
		return Plan{}, err
	}
	plan := Plan{Argv: codexCommand(runtime, codexOverrides(e["HB_MODEL_URL"], e["HB_MODEL"], effort)),
		Env: codexEnvironment(e, home, runtime).list(), Stdin: e["HB_BRIEF"], Dirs: []string{home}}
	if researcher, ok := e["HB_RESEARCHER"]; ok && researcher != "" {
		src, err := checkCodexHome(filepath.Join(researcher, "codex-home"))
		if err != nil {
			return Plan{}, err
		}
		if src != "" {
			plan.Trees = []Tree{{From: src, To: home}}
		}
	}
	return plan, nil
}
