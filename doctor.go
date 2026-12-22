package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
	"harness-builder/internal/gateway"
	"harness-builder/internal/plan"
	"harness-builder/internal/products"
	"harness-builder/internal/project"
	"harness-builder/internal/site"
	"harness-builder/internal/window"
)

type doctorRow struct {
	what    string
	problem string
}

type doctorUpstreamSettings struct {
	upstreamURL string
	keyEnv      string
	authHeader  string
	authPrefix  string
}

type doctorDescriptor struct {
	api       string
	program   string
	version   []string
	launcher  string
	harness   string
	developer string
	settings  map[string]any
}

type doctorPlaceholderHit struct {
	key   string
	value string
}

type doctorProjectInfo struct {
	parsed           bool
	loaded           bool
	loadFailed       bool
	fileProgram      bool
	raw              map[string]any
	project          *project.Project
	solverModel      string
	developerModel   string
	solverProduct    string
	developerProduct string
	solverHarness    string
}

var doctorPlaceholder = regexp.MustCompile(`<[^<>\n]+>`)
var doctorExpansion = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)
var doctorFileName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func doctorCLI(args []string, given string, jsonMode bool) (int, bool) {
	if !standalone() {
		return 0, false
	}
	requested, model, usage := doctorParseArgs(args)
	if usage != "" {
		return doctorUsage(jsonMode, usage)
	}
	end, err := window.Intake()
	if err != nil {
		return intakeFailure(jsonMode, "doctor", "CONFIG_INVALID", err.Error(), "resolve_issues"), true
	}
	if end != 0 {
		if requested {
			return intakeFailure(jsonMode, "doctor", "INTAKE_ONLY",
				"INTAKE_ONLY: return to the original terminal for separate authorization.", "resolve_issues"), true
		}
		if window.Expired(end) {
			return deadlineFailure(jsonMode, "doctor"), true
		}
	}
	root, err := os.Getwd()
	if err != nil {
		return doctorFailure(jsonMode, err.Error(), 1)
	}
	path, found, err := site.Find(root, given, false)
	if err != nil {
		return doctorFailure(jsonMode, err.Error(), 1)
	}
	if !found {
		places := []string{filepath.Join(root, "site.toml")}
		if home, e := os.UserHomeDir(); e == nil {
			places = append(places, filepath.Join(home, ".config", "harness-builder", "site.toml"))
		} else {
			places = append(places, "~/.config/harness-builder/site.toml")
		}
		return doctorFailure(jsonMode, "no site file found; looked at --site, $HB_SITE, "+strings.Join(places, ", "), 1)
	}
	station, err := site.Load(path)
	if err != nil {
		message := err.Error()
		if strings.Contains(message, "[models]") && strings.Contains(message, "expected an environment variable name") {
			message += "; write the name of the environment variable that holds the key, not the key itself"
		}
		return doctorFailure(jsonMode, message, 1)
	}
	secrets := doctorSecrets(station)
	rows, err := doctorRows(station, root, requested, model, secrets)
	if err != nil {
		msg := doctorSanitize(strings.Join(strings.Fields(err.Error()), " "), secrets)
		return doctorFailure(jsonMode, msg, 1)
	}
	code := 0
	issues := []plan.Object{}
	for i := range rows {
		rows[i].problem = doctorSanitize(rows[i].problem, secrets)
		if rows[i].problem != "" {
			code = 1
			issues = append(issues, plan.Issue("SITE_INVALID", rows[i].what, rows[i].problem))
		}
	}
	if jsonMode {
		next := "plan"
		if len(issues) > 0 {
			next = "resolve_issues"
		}
		row := plan.Object{
			"schema_version": 1,
			"stage":          "doctor",
			"site":           path,
			"ready":          len(issues) == 0,
			"issues":         issues,
			"next_action":    next,
		}
		if json.NewEncoder(os.Stdout).Encode(row) != nil {
			return 1, true
		}
		return code, true
	}
	fmt.Fprintf(os.Stdout, "site file: %s\n", path)
	for _, row := range rows {
		if row.problem == "" {
			fmt.Fprintf(os.Stdout, "ok  %s\n", row.what)
		} else {
			fmt.Fprintf(os.Stdout, "PROBLEM  %s: %s\n", row.what, row.problem)
		}
	}
	return code, true
}

func doctorParseArgs(args []string) (bool, string, string) {
	rest := args
	if len(rest) > 0 && rest[0] == "doctor" {
		rest = rest[1:]
	}
	requested, model := false, ""
	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		if arg == "--model" {
			requested, model = true, ""
			if i+1 < len(rest) && !strings.HasPrefix(rest[i+1], "-") {
				i++
				model = rest[i]
			}
			continue
		}
		if strings.HasPrefix(arg, "--model=") {
			requested, model = true, strings.TrimPrefix(arg, "--model=")
			continue
		}
		return false, "", "unrecognized arguments: " + arg
	}
	return requested, model, ""
}

func doctorUsage(jsonMode bool, message string) (int, bool) {
	if jsonMode {
		_ = json.NewEncoder(os.Stdout).Encode(plan.Object{
			"schema_version": 1,
			"stage":          "arguments",
			"ready":          false,
			"plan_id":        nil,
			"evaluation_id":  nil,
			"issues":         []plan.Object{plan.Issue("USAGE_ERROR", "argv", message)},
			"next_action":    "check_usage",
			"next_command":   []string{"hb-host", "--help"},
		})
	} else {
		fmt.Fprintln(os.Stderr, "hb-host:", message)
	}
	return 2, true
}

func doctorFailure(jsonMode bool, message string, status int) (int, bool) {
	code, action := "REQUEST_REFUSED", "resolve_issues"
	if tag, _, ok := strings.Cut(message, ":"); ok && doctorUppercaseTag(tag) {
		code = tag
	}
	switch code {
	case "PLAN_CHANGED", "PROJECT_EXISTS":
		action = "plan"
	case "PLAN_CONFIRMATION_REQUIRED":
		action = "confirm_plan"
	case "MODEL_ENV_REQUIRED":
		action = "configure_model"
	case "TIME_LIMIT":
		action = "review_budget"
	}
	if jsonMode {
		issue := plan.Issue(code, "doctor", message)
		issue["requires_user"] = action == "confirm_plan" || action == "plan" ||
			action == "review_budget" || action == "configure_model"
		_ = json.NewEncoder(os.Stdout).Encode(plan.Object{
			"schema_version": 1,
			"stage":          "doctor",
			"ready":          false,
			"issues":         []plan.Object{issue},
			"next_action":    action,
		})
	} else {
		fmt.Fprintln(os.Stderr, "hb-host:", message)
	}
	return status, true
}

func doctorUppercaseTag(tag string) bool {
	upper := false
	for _, r := range tag {
		if r >= 'A' && r <= 'Z' {
			upper = true
			continue
		}
		if r >= '0' && r <= '9' || r == '_' {
			continue
		}
		return false
	}
	return upper
}

func doctorTable(data map[string]any, key string) map[string]any {
	if data == nil {
		return nil
	}
	value, _ := data[key].(map[string]any)
	return value
}

func doctorInteger(value any) int64 {
	switch n := value.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}

func doctorJSONText(value any) string {
	var builder strings.Builder
	enc := json.NewEncoder(&builder)
	enc.SetEscapeHTML(false)
	if enc.Encode(value) != nil {
		return fmt.Sprint(value)
	}
	return strings.TrimSuffix(builder.String(), "\n")
}

func doctorRepr(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `'`, `\'`)
	value = strings.ReplaceAll(value, "\n", `\n`)
	return "'" + value + "'"
}

func doctorCollapse(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

func doctorTruncate(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit])
}

func doctorSecrets(station *site.Site) []string {
	seen := map[string]bool{}
	values := []string{}
	for _, role := range []string{"solver", "developer"} {
		key := station.ModelField(role, "upstream_key_env")
		if key == "" {
			continue
		}
		if value := os.Getenv(key); value != "" && !seen[value] {
			seen[value] = true
			values = append(values, value)
		}
	}
	sort.Slice(values, func(i, j int) bool {
		if len(values[i]) != len(values[j]) {
			return len(values[i]) > len(values[j])
		}
		return values[i] < values[j]
	})
	return values
}

func doctorSanitize(text string, secrets []string) string {
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "***")
		}
	}
	return text
}

func doctorCapabilities() string {
	host := site.Host()
	get := func(key string) string {
		if value, ok := host[key].(string); ok {
			return value
		}
		return ""
	}
	return fmt.Sprintf("{'system': %s, 'arch': %s, 'kernel': %s, 'libc': %s, 'python': None, 'executable': %s, 'isolation': False, 'network': %s}",
		doctorRepr(get("system")), doctorRepr(get("arch")), doctorRepr(get("kernel")),
		doctorRepr(get("libc")), doctorRepr(get("executable")), doctorRepr(get("network")))
}

func doctorUpstream(models map[string]any, role string) doctorUpstreamSettings {
	text := func(key, fallback string) string {
		if value, ok := models[key].(string); ok {
			return value
		}
		return fallback
	}
	solver := doctorUpstreamSettings{
		upstreamURL: text("upstream_url", ""),
		keyEnv:      text("upstream_key_env", ""),
		authHeader:  text("upstream_auth_header", "x-api-key"),
		authPrefix:  text("upstream_auth_prefix", ""),
	}
	if role == "solver" {
		return solver
	}
	header, prefix := solver.authHeader, solver.authPrefix
	_, hasHeader := models["developer_upstream_auth_header"]
	_, hasPrefix := models["developer_upstream_auth_prefix"]
	if hasHeader || hasPrefix {
		header = text("developer_upstream_auth_header", "")
		if header == "" {
			header = "x-api-key"
		}
		prefix = text("developer_upstream_auth_prefix", "")
	}
	upstream := text("developer_upstream_url", "")
	if upstream == "" {
		upstream = solver.upstreamURL
	}
	key := text("developer_upstream_key_env", "")
	if key == "" {
		key = solver.keyEnv
	}
	return doctorUpstreamSettings{upstreamURL: upstream, keyEnv: key, authHeader: header, authPrefix: prefix}
}

func doctorURLProblem(address, name string) string {
	problem := ""
	expanded := doctorExpansion.ReplaceAllStringFunc(address, func(match string) string {
		parts := doctorExpansion.FindStringSubmatch(match)
		if value, found := os.LookupEnv(parts[1]); found {
			return value
		}
		if parts[2] == "" && problem == "" {
			problem = "environment variable " + parts[1] + " is not set"
		}
		return parts[3]
	})
	if problem != "" {
		return problem
	}
	u, err := url.Parse(expanded)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return name + " is not an http(s):// address without credentials"
	}
	return ""
}

func doctorRows(station *site.Site, root string, requested bool, model string, secrets []string) ([]doctorRow, error) {
	rows := []doctorRow{{what: "trusted-native (no isolation): " + doctorCapabilities()}}
	sol := doctorUpstream(station.Models, "solver")
	dev := doctorUpstream(station.Models, "developer")
	separate := sol != dev
	keyOK := os.Getenv(sol.keyEnv) != ""
	urlProblem := doctorURLProblem(sol.upstreamURL, "upstream_url")
	urlOK := urlProblem == ""
	problem := ""
	if !keyOK {
		problem = fmt.Sprintf("not set; export %s=<the key> in this shell before check, baseline, develop or exam", sol.keyEnv)
	}
	rows = append(rows, doctorRow{what: "model key $" + sol.keyEnv, problem: problem})
	problem = ""
	if !urlOK {
		problem = fmt.Sprintf("%s; correct [models] in %s", urlProblem, station.Path)
	}
	rows = append(rows, doctorRow{what: "model service address", problem: problem})
	devKeyOK, devURLOK := true, true
	if dev.keyEnv != sol.keyEnv {
		devKeyOK = os.Getenv(dev.keyEnv) != ""
		problem = ""
		if !devKeyOK {
			problem = fmt.Sprintf("not set; export %s=<the key> in this shell before check, develop or exam", dev.keyEnv)
		}
		rows = append(rows, doctorRow{what: "developer model key $" + dev.keyEnv, problem: problem})
	}
	if dev.upstreamURL != sol.upstreamURL {
		devProblem := doctorURLProblem(dev.upstreamURL, "developer_upstream_url")
		devURLOK = devProblem == ""
		problem = ""
		if !devURLOK {
			problem = fmt.Sprintf("%s; correct [models] in %s", devProblem, station.Path)
		}
		rows = append(rows, doctorRow{what: "developer model service address", problem: problem})
	}

	info := doctorProjectInfo{}
	var usedProducts map[string]bool
	hasProject := false
	projPathRaw := filepath.Join(root, "project.toml")
	projDisplay := projPathRaw
	if resolved, err := filepath.EvalSymlinks(projPathRaw); err == nil {
		projDisplay = resolved
	} else if abs, err := filepath.Abs(projPathRaw); err == nil {
		projDisplay = abs
	}
	var projProblems []string
	if _, err := os.Lstat(projPathRaw); err == nil {
		hasProject = true
		raw, readErr := os.ReadFile(projPathRaw)
		switch {
		case readErr != nil:
			projProblems = append(projProblems, fmt.Sprintf("%s: cannot read it (%s)", projDisplay, doctorErrnoText(readErr)))
		case !utf8.Valid(raw):
			projProblems = append(projProblems, projDisplay+": not UTF-8 text")
		default:
			var data map[string]any
			if err := toml.Unmarshal(raw, &data); err != nil {
				projProblems = append(projProblems, fmt.Sprintf("%s: TOML syntax error: %s", projDisplay, err.Error()))
			} else {
				info.parsed, info.raw = true, data
				info.fileProgram = doctorFileProgram(data)
				var hits []doctorPlaceholderHit
				doctorFindPlaceholders(data, "", &hits)
				if len(hits) > 0 {
					shown := make([]string, len(hits))
					for i, hit := range hits {
						shown[i] = hit.key + " = " + doctorJSONText(hit.value)
					}
					projProblems = append(projProblems, "replace <...> placeholder(s): "+strings.Join(shown, ", "))
				}
				used := map[string]bool{}
				for _, section := range []string{"solver", "agent", "developer"} {
					if table := doctorTable(data, section); table != nil {
						if product, ok := table["product"].(string); ok && strings.TrimSpace(product) != "" {
							used[product] = true
						}
					}
				}
				if len(used) > 0 {
					usedProducts = used
				}
				doctorExtractProject(&info)
				if solver := doctorTable(data, "solver"); solver != nil {
					if rawHarness, exists := solver["harness"]; exists {
						harness, ok := rawHarness.(string)
						if !ok || strings.TrimSpace(harness) == "" {
							projProblems = append(projProblems, fmt.Sprintf("project.toml [solver] harness = %s: expected text", doctorJSONText(rawHarness)))
						} else {
							info.solverHarness = harness
						}
					}
				}
				loaded, loadErr := project.Load(root, station.Path)
				if loadErr != nil {
					info.loadFailed = true
					projProblems = append(projProblems, loadErr.Error())
				} else {
					info.loaded, info.project = true, loaded
				}
			}
		}
	}

	names := make([]string, 0, len(station.Products))
	for name := range station.Products {
		names = append(names, name)
	}
	sort.Strings(names)
	productRows := []doctorRow{}
	descriptors := map[string]doctorDescriptor{}
	descriptorErrors := map[string]string{}
	for _, name := range names {
		if usedProducts != nil && !usedProducts[name] {
			continue
		}
		row, desc, descErr := doctorProductRow(station, name, station.Products[name])
		productRows = append(productRows, row)
		descriptors[name] = desc
		if descErr != "" {
			descriptorErrors[name] = descErr
		}
	}
	productInvalid := false
	if info.parsed && !info.loadFailed {
		if message := doctorProjectProductProblem(station, info.solverProduct, "solver", descriptorErrors); message != "" {
			projProblems = append(projProblems, message)
			productInvalid = true
		} else if message := doctorProjectProductProblem(station, info.developerProduct, "developer", descriptorErrors); message != "" {
			projProblems = append(projProblems, message)
			productInvalid = true
		}
	}
	rows = append(rows, doctorRow{what: "project.toml", problem: strings.Join(projProblems, "; ")})
	if info.loaded && info.solverHarness != "" {
		harnessPath := doctorResolve(root, info.solverHarness)
		rows = append(rows, doctorRow{
			what:    fmt.Sprintf("solver harness (%s)", harnessPath),
			problem: doctorSolverHarnessProblem(projDisplay, root, station, info.raw, harnessPath),
		})
	}
	rows = append(rows, productRows...)

	if requested {
		solverAPI, developerAPI := "messages", "messages"
		if info.loaded && !productInvalid {
			if !info.fileProgram {
				solverAPI = doctorProductAPI(station, info.solverProduct, descriptors)
			}
			developerAPI = doctorProductAPI(station, info.developerProduct, descriptors)
		}
		solverModel, developerModel := info.solverModel, info.developerModel
		if info.project != nil {
			if info.project.Agent.Model != "" {
				solverModel = info.project.Agent.Model
			}
			if info.project.Developer.Model != "" {
				developerModel = info.project.Developer.Model
			}
			if info.project.Developer.Product != "" {
				info.developerProduct = info.project.Developer.Product
				developerAPI = doctorProductAPI(station, info.developerProduct, descriptors)
			}
		}
		type target struct{ label, model, role, api string }
		var targets []target
		if model != "" {
			if separate {
				targets = []target{
					{fmt.Sprintf("model %s (solver upstream)", model), model, "solver", solverAPI},
					{fmt.Sprintf("model %s (developer upstream)", model), model, "developer", developerAPI},
				}
			} else {
				targets = []target{{fmt.Sprintf("model %s", model), model, "solver", solverAPI}}
			}
		} else if !hasProject {
			return nil, errors.New("no project.toml here; pass --model NAME to test a model")
		} else if !info.loaded || productInvalid {
			rows = append(rows, doctorRow{what: "model", problem: "not tried (fix project.toml first)"})
		} else if solverModel == "" || developerModel == "" {
			rows = append(rows, doctorRow{what: "model", problem: "not tried (fix project.toml first)"})
		} else if solverModel == developerModel && !separate && solverAPI == developerAPI {
			targets = []target{{fmt.Sprintf("model %s (solver, developer)", solverModel), solverModel, "solver", solverAPI}}
		} else {
			targets = []target{
				{fmt.Sprintf("model %s (solver)", solverModel), solverModel, "solver", solverAPI},
				{fmt.Sprintf("model %s (developer)", developerModel), developerModel, "developer", developerAPI},
			}
		}
		if len(targets) > 0 {
			gwErr := ""
			var gw *gateway.Gateway
			if !keyOK || !urlOK || !devKeyOK || !devURLOK {
				gwErr = "not tried (fix model key/address above)"
			} else {
				expandedSolver, err := site.ExpandURL(sol.upstreamURL)
				cfg := gateway.Config{Timeout: 30}
				if err == nil {
					cfg.Solver = gateway.Endpoint{
						URL: expandedSolver, Key: os.Getenv(sol.keyEnv),
						Header: sol.authHeader, Prefix: sol.authPrefix,
					}
					if separate {
						expandedDeveloper := expandedSolver
						if dev.upstreamURL != sol.upstreamURL {
							expandedDeveloper, err = site.ExpandURL(dev.upstreamURL)
						}
						if err == nil {
							cfg.Developer = &gateway.Endpoint{
								URL: expandedDeveloper, Key: os.Getenv(dev.keyEnv),
								Header: dev.authHeader, Prefix: dev.authPrefix,
							}
						}
					}
				}
				if err == nil {
					gw, err = gateway.New(cfg)
				}
				if err != nil {
					gwErr = doctorTruncate(doctorCollapse(doctorSanitize(err.Error(), secrets)), 200)
				}
			}
			for _, item := range targets {
				problem := ""
				switch {
				case doctorPlaceholder.MatchString(item.model):
					problem = "not tried (replace <...> placeholder in project.toml first)"
				case gwErr != "":
					problem = gwErr
				case gw != nil:
					keyEnv := sol.keyEnv
					if item.role == "developer" {
						keyEnv = dev.keyEnv
					}
					problem = doctorProbe(gw, item.model, item.role, keyEnv, item.api, separate, station.Path, secrets)
				}
				rows = append(rows, doctorRow{what: item.label, problem: doctorSanitize(problem, secrets)})
			}
			if gw != nil {
				gw.Stop()
			}
		}
	}
	return rows, nil
}

func doctorFileProgram(data map[string]any) bool {
	if doctorInteger(data["format"]) != 2 {
		return false
	}
	agent := doctorTable(data, "agent")
	if agent == nil {
		return false
	}
	_, ok := agent["runtime"]
	return ok
}

func doctorExtractProject(info *doctorProjectInfo) {
	if solver := doctorTable(info.raw, "solver"); solver != nil {
		info.solverModel, _ = solver["model"].(string)
		info.solverProduct, _ = solver["product"].(string)
	}
	if agent := doctorTable(info.raw, "agent"); agent != nil {
		if info.solverModel == "" {
			info.solverModel, _ = agent["model"].(string)
		}
		if info.solverProduct == "" {
			info.solverProduct, _ = agent["product"].(string)
		}
	}
	if developer := doctorTable(info.raw, "developer"); developer != nil {
		info.developerModel, _ = developer["model"].(string)
		info.developerProduct, _ = developer["product"].(string)
	}
}

func doctorFindPlaceholders(value any, prefix string, out *[]doctorPlaceholderHit) {
	switch item := value.(type) {
	case string:
		if doctorPlaceholder.MatchString(item) {
			*out = append(*out, doctorPlaceholderHit{key: prefix, value: item})
		}
	case []any:
		for index, child := range item {
			doctorFindPlaceholders(child, fmt.Sprintf("%s[%d]", prefix, index), out)
		}
	case map[string]any:
		keys := make([]string, 0, len(item))
		for key := range item {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			child := item[key]
			name := ""
			if prefix == "" {
				if _, table := child.(map[string]any); table {
					name = "[" + key + "]"
				} else {
					name = key
				}
			} else {
				name = prefix + " " + key
			}
			doctorFindPlaceholders(child, name, out)
		}
	}
}

func doctorErrnoText(err error) string {
	if errors.Is(err, os.ErrPermission) {
		return "permission denied"
	}
	if errors.Is(err, os.ErrNotExist) {
		return "no such file or directory"
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err.Error()
	}
	return err.Error()
}

func doctorPackageProductsDir() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(exe), "runtime", "lib", "python3.13", "site-packages", "harness_builder", "products")
}

func doctorPackageAdapter(adapter string) bool {
	packages := doctorPackageProductsDir()
	if packages == "" {
		return false
	}
	return filepath.Clean(filepath.Dir(filepath.Clean(adapter))) == filepath.Clean(packages)
}

func doctorProductRow(station *site.Site, name string, product site.Product) (doctorRow, doctorDescriptor, string) {
	where := product.Adapter
	suffix := ""
	if !product.Builtin && product.Adapter != "" && !strings.HasPrefix(product.Adapter, products.AdapterPrefix) && !doctorPackageAdapter(product.Adapter) {
		suffix = "; adapter " + product.Adapter
	}
	what := fmt.Sprintf("product %s (%s%s)", name, product.Path, suffix)
	desc := doctorDescriptor{api: "messages"}
	if product.Builtin {
		return doctorRow{what: what}, desc, ""
	}
	if d, ok := products.FromAdapter(product.Adapter); ok {
		api := d.API
		if api == "" {
			api = "messages"
		}
		desc = doctorDescriptor{program: d.Program, api: api}
		problem := products.RuntimeProblem(product.Path, d)
		if problem != "" {
			problem = fmt.Sprintf("%s; correct [products.%s] path in %s", problem, name, station.Path)
		}
		return doctorRow{what: what, problem: problem}, desc, ""
	}
	checked, err := doctorReadDescriptor(where)
	if err != nil {
		problem := fmt.Sprintf("%s; fix that folder, or correct [products.%s] adapter in %s", err.Error(), name, station.Path)
		return doctorRow{what: what, problem: problem}, desc, err.Error()
	}
	desc = checked
	problem := doctorRuntimeProblem(product.Path, desc.program)
	if problem != "" {
		problem = fmt.Sprintf("%s; correct [products.%s] path in %s", problem, name, station.Path)
	}
	return doctorRow{what: what, problem: problem}, desc, ""
}

func doctorRuntimeProblem(runtimePath, program string) string {
	info, err := os.Stat(runtimePath)
	if err != nil || !info.IsDir() {
		return fmt.Sprintf("folder %s not found", runtimePath)
	}
	entry := filepath.Join(runtimePath, filepath.FromSlash(program))
	info, err = os.Stat(entry)
	if err != nil || !info.Mode().IsRegular() || syscall.Access(entry, 1) != nil {
		return fmt.Sprintf("%s is missing or not executable", entry)
	}
	return ""
}

func doctorReadDescriptor(where string) (doctorDescriptor, error) {
	out := doctorDescriptor{api: "messages"}
	info, err := os.Stat(where)
	if err != nil || !info.IsDir() {
		return out, fmt.Errorf("product folder %s not found", where)
	}
	path := filepath.Join(where, "product.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, fmt.Errorf("%s: product.json is missing", where)
		}
		return out, fmt.Errorf("%s: cannot read it (%s)", path, doctorErrnoText(err))
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return out, fmt.Errorf("%s: not valid JSON: %s", path, err.Error())
	}
	desc, ok := decoded.(map[string]any)
	if !ok {
		return out, fmt.Errorf("%s: expected a JSON object {...}", path)
	}
	required := []struct {
		name  string
		what  string
		valid func(any) bool
	}{
		{"launcher", "a text", func(v any) bool { _, ok := v.(string); return ok }},
		{"harness", "a text", func(v any) bool { _, ok := v.(string); return ok }},
		{"version_command", "a list", func(v any) bool { _, ok := v.([]any); return ok }},
		{"settings", "an object", func(v any) bool { _, ok := v.(map[string]any); return ok }},
	}
	for _, item := range required {
		value, exists := desc[item.name]
		if !exists {
			return out, fmt.Errorf("%s: missing key %s", path, item.name)
		}
		if !item.valid(value) {
			return out, fmt.Errorf("%s %s = %s: expected %s", path, item.name, doctorJSONText(value), item.what)
		}
	}
	out.launcher = desc["launcher"].(string)
	out.harness = desc["harness"].(string)
	versionRaw := desc["version_command"].([]any)
	out.settings = desc["settings"].(map[string]any)
	if st, err := os.Stat(filepath.Join(where, out.launcher)); err != nil || !st.Mode().IsRegular() {
		return out, fmt.Errorf("%s: the launcher %s named in product.json is missing", where, out.launcher)
	}
	start := filepath.Join(where, out.harness, "start")
	st, err := os.Stat(start)
	startOK := err == nil && st.Mode().IsRegular() &&
		(syscall.Access(start, 1) == nil || doctorPackageAdapter(where))
	if !startOK {
		return out, fmt.Errorf("%s: the harness folder %s named in product.json has no executable start; add one (chmod +x start)", where, out.harness)
	}
	versions := make([]string, 0, len(versionRaw))
	versionOK := len(versionRaw) > 0
	for _, item := range versionRaw {
		text, ok := item.(string)
		if !ok {
			versionOK = false
			break
		}
		versions = append(versions, text)
	}
	program := ""
	if versionOK {
		program = doctorProgramFromVersion(versions[0])
	}
	if program == "" {
		return out, fmt.Errorf("%s version_command = %s: the first element must be the product's program under /opt/hb/product, for example [\"/opt/hb/product/bin/<program>\", \"--version\"]",
			path, doctorJSONText(desc["version_command"]))
	}
	out.version, out.program = versions, program
	for key, rawSpec := range out.settings {
		spec, ok := rawSpec.(map[string]any)
		valid := false
		if ok {
			if _, ok := spec["request_path"].(string); ok {
				if spec["type"] == "positive_integer" {
					valid = true
				} else if values, ok := spec["values"].([]any); ok && len(values) > 0 {
					valid = true
					for _, value := range values {
						if _, ok := value.(string); !ok {
							valid = false
							break
						}
					}
				}
			}
		}
		if !valid {
			return out, fmt.Errorf("%s settings %s = %s: expected {\"values\": [\"...\", ...], \"request_path\": \"...\"} or {\"type\": \"positive_integer\", \"request_path\": \"...\"}",
				path, key, doctorJSONText(rawSpec))
		}
	}
	if rawDeveloper, exists := desc["developer"]; exists {
		developer, ok := rawDeveloper.(string)
		if !ok {
			return out, fmt.Errorf("%s developer = %s: expected a text", path, doctorJSONText(rawDeveloper))
		}
		if !doctorFileName.MatchString(developer) {
			return out, fmt.Errorf("%s developer = %s: expected a file name inside the product folder", path, doctorJSONText(rawDeveloper))
		}
		if st, err := os.Stat(filepath.Join(where, developer)); err != nil || !st.Mode().IsRegular() {
			return out, fmt.Errorf("%s: the developer launcher %s named in product.json is missing", where, developer)
		}
		out.developer = developer
	}
	if rawAPI, exists := desc["api"]; exists {
		api, ok := rawAPI.(string)
		if !ok {
			return out, fmt.Errorf("%s api = %s: expected a text", path, doctorJSONText(rawAPI))
		}
		if api != "messages" && api != "responses" {
			return out, fmt.Errorf("%s api = %s: expected \"messages\" or \"responses\"", path, doctorJSONText(rawAPI))
		}
		out.api = api
	}
	return out, nil
}

func doctorProgramFromVersion(first string) string {
	if !strings.HasPrefix(first, "/opt/hb/product/") {
		return ""
	}
	for _, segment := range strings.Split(first, "/") {
		if segment == ".." {
			return ""
		}
	}
	cleaned := pathpkg.Clean(first)
	if !strings.HasPrefix(cleaned, "/opt/hb/product/") {
		return ""
	}
	rel := strings.TrimPrefix(cleaned, "/opt/hb/product/")
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return ""
	}
	return rel
}

func doctorProjectProductProblem(station *site.Site, product, section string, descriptorErrors map[string]string) string {
	if product == "" {
		return ""
	}
	entry, ok := station.Products[product]
	if !ok {
		var own []string
		for name := range station.Products {
			if name != "claude-code" && name != "dsh" && name != "codex" {
				own = append(own, name)
			}
		}
		sort.Strings(own)
		ownText := "none"
		if len(own) > 0 {
			ownText = strings.Join(own, ", ")
		}
		message := fmt.Sprintf("unknown product %s; built-in products: claude-code, dsh, codex; products the site file defines: %s; to add one, write [products.%s] with path = \"<runtime folder>\" and adapter = \"<product description folder>\" in the site file",
			doctorRepr(product), ownText, product)
		return fmt.Sprintf("project.toml [%s] product = %s (site file %s): %s",
			section, doctorJSONText(product), station.Path, message)
	}
	if entry.Builtin {
		return ""
	}
	if errText := descriptorErrors[product]; errText != "" {
		return fmt.Sprintf("project.toml [%s] product = %s (site file %s): %s",
			section, doctorJSONText(product), station.Path, errText)
	}
	return ""
}

func doctorProductAPI(station *site.Site, name string, descriptors map[string]doctorDescriptor) string {
	if name == "" {
		return "messages"
	}
	if desc, ok := descriptors[name]; ok {
		if desc.api == "responses" {
			return "responses"
		}
		return "messages"
	}
	product, ok := station.Products[name]
	if !ok || product.Builtin {
		return "messages"
	}
	desc, err := doctorReadDescriptor(product.Adapter)
	if err != nil {
		return "messages"
	}
	if desc.api == "responses" {
		return "responses"
	}
	return "messages"
}

func doctorProbe(gw *gateway.Gateway, model, role, keyEnv, api string, separate bool, sitePath string, secrets []string) string {
	response, err := gw.Ask(gateway.Probe{Model: model, Role: role, API: api})
	if err != nil {
		return doctorTruncate(doctorCollapse(doctorSanitize(err.Error(), secrets)), 200)
	}
	status, _ := response["status"].(int)
	body, _ := response["body"].(string)
	body = doctorSanitize(body, secrets)
	if status >= 200 && status < 300 {
		return ""
	}
	if status == 401 || status == 403 {
		authKey := "auth"
		if role == "developer" && separate {
			authKey = "developer_auth"
		}
		return fmt.Sprintf("HTTP %d; check $%s and [models] %s in %s", status, keyEnv, authKey, sitePath)
	}
	message := body
	var parsed map[string]any
	if json.Unmarshal([]byte(body), &parsed) == nil {
		if failure, ok := parsed["error"].(map[string]any); ok {
			if text, ok := failure["message"].(string); ok {
				message = text
			}
		}
	}
	snippet := doctorTruncate(doctorCollapse(doctorSanitize(message, secrets)), 200)
	if snippet != "" {
		return fmt.Sprintf("HTTP %d: %s", status, snippet)
	}
	return fmt.Sprintf("HTTP %d", status)
}

func doctorResolve(base, value string) string {
	if value == "~" || strings.HasPrefix(value, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			value = filepath.Join(home, value[1:])
		}
	}
	if !filepath.IsAbs(value) {
		value = filepath.Join(base, value)
	}
	if resolved, err := filepath.EvalSymlinks(value); err == nil {
		return resolved
	}
	if abs, err := filepath.Abs(value); err == nil {
		return abs
	}
	return filepath.Clean(value)
}

func doctorOverlap(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if a == b {
		return true
	}
	inside := func(parent, child string) bool {
		rel, err := filepath.Rel(parent, child)
		if err != nil || rel == "." || rel == ".." {
			return false
		}
		return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	return inside(a, b) || inside(b, a)
}

func doctorSolverHarnessProblem(projPath, root string, station *site.Site, data map[string]any, harness string) string {
	if info, err := os.Stat(harness); err != nil || !info.IsDir() {
		return fmt.Sprintf("%s [solver] harness: folder %s not found", projPath, harness)
	}
	start := filepath.Join(harness, "start")
	if info, err := os.Stat(start); err != nil || !info.Mode().IsRegular() || syscall.Access(start, 1) != nil {
		return fmt.Sprintf("%s [solver] harness: %s has no executable start", projPath, harness)
	}
	stateName := "state"
	if value, ok := data["state"].(string); ok && strings.TrimSpace(value) != "" {
		stateName = value
	}
	statePath := doctorResolve(root, stateName)
	scenarioPath := doctorResolve(root, "scenario")
	type apartPath struct{ label, path string }
	apart := []apartPath{
		{"project.toml state", statePath},
		{"scenario directory", scenarioPath},
	}
	if tasks := doctorTable(data, "tasks"); tasks != nil {
		if value, ok := tasks["path"].(string); ok && strings.TrimSpace(value) != "" {
			apart = append(apart, apartPath{"project.toml [tasks] path", doctorResolve(root, value)})
		}
	}
	if value, ok := station.Raw["task_bank"].(string); ok && strings.TrimSpace(value) != "" {
		apart = append(apart, apartPath{"site.toml task_bank", doctorResolve(filepath.Dir(station.Path), value)})
	}
	for _, item := range apart {
		if doctorOverlap(harness, item.path) {
			hint := ""
			if item.path == statePath {
				hint = "; export it first with hb-host export DIR"
			}
			return fmt.Sprintf("%s [solver] harness: %s overlaps %s %s%s", projPath, harness, item.label, item.path, hint)
		}
	}
	return ""
}
