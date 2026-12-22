package products

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
)

var dshEfforts = []string{"high", "max"}

var (
	pluginID = regexp.MustCompile(`^hb-local-[a-z0-9-]+$`)
	// Python's \w is Unicode-aware; letters, numbers and _ approximate it.
	pluginName = regexp.MustCompile(`^\./(?:[\p{L}\p{N}_-]+/)*[\p{L}\p{N}_-]+\.mjs$`)
)

// dshPluginArgs is --patch for the folder's own plugins, which may only add
// rows under plugins/ (Python plugin_args).
func dshPluginArgs(folder string) ([]string, error) {
	root := filepath.Join(folder, "plugins")
	patch := filepath.Join(root, "cordis.patch.json")
	if isLink(root) || isLink(patch) {
		return nil, errors.New("plugins/ and its patch must not be links")
	}
	if _, err := os.Stat(patch); err != nil {
		return nil, nil
	}
	raw, err := os.ReadFile(patch)
	if err != nil {
		return nil, errors.New("cannot read plugins/cordis.patch.json")
	}
	var rows []any
	if json.Unmarshal(raw, &rows) != nil || rows == nil {
		return nil, errors.New("expected a JSON list in plugins/cordis.patch.json")
	}
	ids := map[string]bool{}
	for _, item := range rows {
		obj, ok := item.(map[string]any)
		insert, isList := obj["insert"].([]any)
		if !ok || len(obj) != 1 || !isList {
			return nil, errors.New("a harness patch may only insert plugin rows")
		}
		for _, entry := range insert {
			if err := checkPluginRow(root, entry, ids); err != nil {
				return nil, err
			}
		}
	}
	return []string{"--patch", patch}, nil
}

func checkPluginRow(root string, entry any, ids map[string]bool) error {
	row, ok := entry.(map[string]any)
	if !ok {
		return errors.New("invalid plugin row")
	}
	for key := range row {
		if key != "name" && key != "id" && key != "config" {
			return errors.New("invalid plugin row")
		}
	}
	ident, ok := row["id"].(string)
	if !ok || !pluginID.MatchString(ident) || ids[ident] {
		return errors.New("plugin row ids must be unique and start with hb-local-")
	}
	ids[ident] = true
	name, ok := row["name"].(string)
	if !ok || !pluginName.MatchString(name) {
		return errors.New("a plugin entry must be ./name.mjs under plugins/")
	}
	file := filepath.Join(root, name)
	resolved, err := filepath.EvalSymlinks(file)
	if err == nil {
		resolved, err = filepath.Abs(resolved)
	}
	info, statErr := os.Stat(file)
	if err != nil || resolved != file || statErr != nil || !info.Mode().IsRegular() {
		return errors.New("a plugin entry must be a regular file")
	}
	if config, present := row["config"]; present {
		if _, ok := config.(map[string]any); !ok {
			return errors.New("a plugin config must be an object")
		}
	}
	return nil
}

// dshRoute is home/route.yml directing DSH to base and model with auxiliary
// plugins off. JSON is valid YAML; it names the key variable, never the key.
func dshRoute(home, base, model, effort string) File {
	modelConfig := []kv{{"provider", "deepseek-official"}, {"model", model}}
	provider := []kv{{"baseURL", base}, {"apiKeyEnv", "HB_MODEL_KEY"}}
	if effort != "" {
		modelConfig = append(modelConfig, kv{"reasoningEffort", effort})
		provider = append(provider, kv{"reasoningEffort", effort})
	}
	rows := []any{
		// The shipped title generator makes an extra call without thinking; session
		// logs and the plugin inventory would be sent as extra request fields.
		[]kv{{"id", "session-title-llm"}, {"disabled", true}},
		[]kv{{"id", "session-log-deepseek"}, {"disabled", true}},
		[]kv{{"id", "plugin-package-inventory-deepseek"}, {"disabled", true}},
		[]kv{{"id", "agent-default-model"}, {"config", modelConfig}},
		[]kv{{"id", "llm-deepseek"}, {"config", provider}},
	}
	return File{Path: filepath.Join(home, "route.yml"), Data: []byte(pyDumps(rows)), Mode: 0o600}
}

// dshEnvironment strips inherited DSH_/DEEPSEEK_ variables and sets DSH_HOME.
func dshEnvironment(e environ, home, base string) environ {
	out := e.clone()
	out.dropPrefixes("DSH_", "DEEPSEEK_")
	out["DSH_HOME"] = home
	out["DSH_TELEMETRY_DISABLED"] = "1"
	out["DEEPSEEK_BASE_URL"] = base
	return out
}

func dshArgv(binary string, plugins []string, overlay string) []string {
	argv := append([]string{binary, "headless"}, plugins...)
	return append(argv, "--patch", overlay, "--json", "--permission-mode", "danger-full-access",
		"--approval-policy", "never", "-")
}

func dshSolver(f Fixed, runtime string, args []string, e environ) (Plan, error) {
	if len(args) > 0 {
		return Plan{}, errors.New("the DSH launcher takes the task on stdin and no arguments")
	}
	if err := f.checkKeys("DSH", "reasoning_effort"); err != nil {
		return Plan{}, err
	}
	effort, err := f.effort("DSH", dshEfforts...)
	if err != nil {
		return Plan{}, err
	}
	if err := e.require("HB_MODEL_URL"); err != nil {
		return Plan{}, err
	}
	base := e["HB_MODEL_URL"]
	harness, err := harnessDir(e)
	if err != nil {
		return Plan{}, err
	}
	logs, err := logsDir(e)
	if err != nil {
		return Plan{}, err
	}
	home := filepath.Join(logs, "dsh-home")
	overlay := dshRoute(home, base, f.Model, effort)
	plugins, err := dshPluginArgs(harness)
	if err != nil {
		return Plan{}, err
	}
	// With edited source in the harness, the runtime's loader reads it from $HB_HARNESS/product.
	name := "dsh"
	if isDir(filepath.Join(harness, "product")) {
		name = "dsh-from-snapshot"
	}
	return Plan{Argv: dshArgv(program(runtime, name), plugins, overlay.Path),
		Env: dshEnvironment(e, home, base).list(), Dirs: []string{home}, Files: []File{overlay}}, nil
}

func dshDeveloper(args []string, e environ) (Plan, error) {
	effort := ""
	switch {
	case len(args) == 0:
	case len(args) == 2 && args[0] == "--effort" && slices.Contains(dshEfforts, args[1]):
		effort = args[1]
	default:
		return Plan{}, errors.New("dsh developer supports only no arguments or --effort high|max")
	}
	if err := e.require("HB_MODEL_URL", "HB_MODEL", "HB_MODEL_KEY", "HOME", "HB_BRIEF"); err != nil {
		return Plan{}, err
	}
	runtime, err := absEnv(e, "HB_DEVELOPER_RUNTIME")
	if err != nil {
		return Plan{}, err
	}
	base := e["HB_MODEL_URL"]
	home := filepath.Join(e["HOME"], ".dsh")
	overlay := dshRoute(home, base, e["HB_MODEL"], effort)
	env := dshEnvironment(e, home, base)
	binary := program(runtime, "dsh")
	var plugins []string
	if researcher, ok := env["HB_RESEARCHER"]; ok {
		plugins, err = dshPluginArgs(researcher)
		if err != nil {
			return Plan{}, err
		}
		source := ""
		if isDir(filepath.Join(researcher, "product")) {
			source = researcher
		} else if stock, ok := env["HB_DSH_STOCK"]; ok {
			source = stock
		}
		if source != "" {
			env["HB_HARNESS"] = source
			binary = program(runtime, "dsh-from-snapshot")
		}
	}
	return Plan{Argv: dshArgv(binary, plugins, overlay.Path), Env: env.list(), Stdin: e["HB_BRIEF"],
		Dirs: []string{home}, Files: []File{overlay}}, nil
}
