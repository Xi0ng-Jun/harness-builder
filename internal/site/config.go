// Package site resolves and validates trusted-native station settings without
// running any product or contacting an upstream service.
package site

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/pelletier/go-toml/v2"
)

const Backend = "trusted-native"
const Warning = "TRUSTED NATIVE: programs and graders run as your user with host filesystem and network access. No isolation or blind exams. Use only reviewed projects and non-sensitive data."

type table = map[string]any

type Product struct {
	Path, Adapter string
	Builtin       bool
}

type Site struct {
	Path, Digest, DefaultModel string
	Models                     table
	Products                   map[string]Product
	Raw                        table
}

var variable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var expansion = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)

func URLConfigured(address string) bool {
	return URLProblem(address) == ""
}

func URLProblem(address string) string {
	_, err := ExpandURL(address)
	if err != nil {
		return err.Error()
	}
	return ""
}

func ExpandURL(address string) (string, error) {
	problem := ""
	expanded := expansion.ReplaceAllStringFunc(address, func(match string) string {
		parts := expansion.FindStringSubmatch(match)
		if value, found := os.LookupEnv(parts[1]); found {
			return value
		}
		if parts[2] == "" && problem == "" {
			problem = "environment variable " + parts[1] + " is not set"
		}
		return parts[3]
	})
	u, err := url.Parse(expanded)
	if problem != "" {
		return "", errors.New(problem)
	}
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return "", errors.New("upstream_url is not an http(s):// address without credentials")
	}
	return expanded, nil
}

func (s *Site) ModelField(role, key string) string {
	if role == "developer" {
		if v, ok := s.Models["developer_"+key].(string); ok {
			return v
		}
	}
	v, _ := s.Models[key].(string)
	return v
}

// Summarize configuration locally. Never publish expanded URLs or key values.
func (s *Site) ModelStatus(restricted bool) table {
	if restricted {
		return table{"probed": false, "check_in_original_terminal": true}
	}
	if s == nil {
		s = &Site{Models: table{"upstream_url": "${ANTHROPIC_BASE_URL}", "upstream_key_env": "ANTHROPIC_AUTH_TOKEN"}}
	}
	result := table{"probed": false}
	for _, role := range []string{"solver", "developer"} {
		key, address := s.ModelField(role, "upstream_key_env"), s.ModelField(role, "upstream_url")
		var name any
		if mid, ok := strings.CutPrefix(address, "${"); ok && strings.HasSuffix(mid, "}") && variable.MatchString(mid[:len(mid)-1]) {
			name = mid[:len(mid)-1]
		}
		result[role] = table{"key_env": key, "key_configured": os.Getenv(key) != "", "url_env": name, "url_configured": URLConfigured(address)}
	}
	return result
}

func (s *Site) LaunchIssues() []table {
	issues := []table{}
	seen := map[string]bool{}
	for _, role := range []string{"solver", "developer"} {
		key := s.ModelField(role, "upstream_key_env")
		if os.Getenv(key) == "" && !seen[key] {
			seen[key] = true
			issues = append(issues, issue("KEY_REQUIRED", key, "Set $"+key+" in the launch environment.", true))
		}
		if msg := URLProblem(s.ModelField(role, "upstream_url")); msg != "" && !seen[msg] {
			seen[msg] = true
			issues = append(issues, issue("SERVICE_REQUIRED", "models", msg, true))
		}
	}
	return issues
}

func regular(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func resolve(base, value string) (string, error) {
	if value == "~" || strings.HasPrefix(value, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		value = filepath.Join(home, value[1:])
	}
	if !filepath.IsAbs(value) {
		value = filepath.Join(base, value)
	}
	if path, err := filepath.EvalSymlinks(value); err == nil {
		return path, nil
	}
	return filepath.Abs(value)
}

func Find(root, given string, local bool) (string, bool, error) {
	env := os.Getenv("HB_SITE")
	path := filepath.Join(root, "site.toml")
	if local {
		if given != "" || env != "" {
			return "", false, errors.New("For --local, omit --site and unset HB_SITE first.")
		}
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return path, false, nil
		}
		if err != nil {
			return "", false, err
		}
		if !info.Mode().IsRegular() {
			return "", false, errors.New("Refusing linked or non-file local site.toml")
		}
		return path, true, nil
	}
	for _, source := range []struct{ name, value string }{{"--site", given}, {"HB_SITE", env}} {
		if source.value != "" {
			p, err := resolve(root, source.value)
			if err != nil {
				return "", false, err
			}
			if !regular(p) {
				return "", false, fmt.Errorf("%s names %s, which is not a file", source.name, p)
			}
			return p, true, nil
		}
	}
	if !regular(path) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false, err
		}
		path = filepath.Join(home, ".config/harness-builder/site.toml")
	}
	if !regular(path) {
		return path, false, nil
	}
	p, err := filepath.EvalSymlinks(path)
	return p, true, err
}

// Decode into maps first: the TOML keys in the approval contract are case
// sensitive and an explicitly supplied empty string differs from omission.
func fields(m table, required, optional string) error {
	allowed := map[string]bool{}
	for _, k := range strings.Fields(required) {
		if _, ok := m[k]; !ok {
			return fmt.Errorf("missing %s", k)
		}
		allowed[k] = true
	}
	for _, k := range strings.Fields(optional) {
		allowed[k] = true
	}
	for k := range m {
		if !allowed[k] {
			return fmt.Errorf("unknown key %s", k)
		}
	}
	return nil
}

func text(v any) bool {
	s, ok := v.(string)
	return ok && strings.TrimSpace(s) != "" && !strings.ContainsRune(s, 0)
}

func number(v any) float64 {
	switch n := v.(type) {
	case int64:
		return float64(n)
	case float64:
		if !math.IsInf(n, 0) {
			return n
		}
	}
	return math.NaN()
}

func parseModels(m table) error {
	if err := fields(m, "upstream_url upstream_key_env", `auth developer_auth upstream_auth_header upstream_auth_prefix
 developer_upstream_url developer_upstream_key_env developer_upstream_auth_header developer_upstream_auth_prefix
 listen_host listen_port url_host`); err != nil {
		return fmt.Errorf("[models]: %w", err)
	}
	for k, v := range m {
		if k == "listen_port" {
			if _, ok := v.(int64); !ok {
				return errors.New("listen_port: expected a whole number")
			}
			continue
		}
		if !text(v) && !(strings.HasSuffix(k, "auth_prefix") && v == "") {
			return fmt.Errorf("[models] %s: expected text", k)
		}
		if strings.HasSuffix(k, "_key_env") && !variable.MatchString(v.(string)) {
			return fmt.Errorf("[models] %s: expected an environment variable name", k)
		}
	}
	for _, prefix := range []string{"", "developer_"} {
		auth := prefix + "auth"
		h, p := prefix+"upstream_auth_header", prefix+"upstream_auth_prefix"
		if m[auth] == nil {
			continue
		}
		if m[h] != nil || m[p] != nil {
			return fmt.Errorf("[models]: cannot combine %s with %s or %s", auth, h, p)
		}
		switch m[auth] {
		case "bearer":
			m[h], m[p] = "authorization", "Bearer "
		case "x-api-key":
			if prefix != "" {
				m[h], m[p] = "x-api-key", ""
			}
		default:
			return fmt.Errorf("[models] %s: expected x-api-key or bearer", auth)
		}
		delete(m, auth)
	}
	return nil
}

func Parse(path string, raw []byte) (*Site, error) {
	var data table
	if err := toml.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("%s: TOML syntax error", path)
	}
	if data["backend"] != Backend {
		return nil, errors.New("Legacy site: host execution is never implicit. Use prepare --local --apply in a fresh directory.")
	}
	if err := fields(data, "backend reserve_seconds stop_grace_seconds models developer products", "default_model task_bank gateway_wait_share_max"); err != nil {
		return nil, err
	}
	for _, k := range []string{"reserve_seconds", "stop_grace_seconds"} {
		if !(number(data[k]) > 0) {
			return nil, fmt.Errorf("%s: must be more than 0", k)
		}
	}
	if v, ok := data["gateway_wait_share_max"]; ok && !(number(v) >= 0 && number(v) <= 1) {
		return nil, errors.New("gateway_wait_share_max: must be between 0 and 1")
	}
	for _, k := range []string{"default_model", "task_bank"} {
		if v, ok := data[k]; ok && !text(v) {
			return nil, fmt.Errorf("%s: expected text", k)
		}
	}
	dev, ok := data["developer"].(table)
	if !ok || fields(dev, "", "args") != nil {
		return nil, errors.New("invalid [developer] table")
	}
	if v, ok := dev["args"]; ok {
		args, ok := v.([]any)
		if !ok {
			return nil, errors.New("expected developer args list")
		}
		for _, arg := range args {
			if !text(arg) {
				return nil, errors.New("invalid developer argument")
			}
		}
	}
	settings, _ := data["models"].(table)
	models := maps.Clone(settings)
	if err := parseModels(models); err != nil {
		return nil, err
	}
	products, ok := data["products"].(table)
	if !ok {
		return nil, errors.New("invalid [products] table")
	}
	s := &Site{Path: path, Digest: fmt.Sprintf("%x", sha256.Sum256(raw)), Raw: data, Models: models, Products: map[string]Product{}}
	s.DefaultModel, _ = data["default_model"].(string)
	for name, entry := range products {
		conf, _ := entry.(table)
		if name == "portable" && len(conf) == 1 && conf["builtin"] == true {
			s.Products[name] = Product{Path: "@portable", Builtin: true}
			continue
		}
		if fields(conf, "path", "adapter") != nil || !text(conf["path"]) {
			return nil, fmt.Errorf("invalid [products.%s]", name)
		}
		dest, err := resolve(filepath.Dir(path), conf["path"].(string))
		if err != nil {
			return nil, err
		}
		p := Product{Path: dest}
		if value, exists := conf["adapter"]; exists {
			if !text(value) {
				return nil, fmt.Errorf("[products.%s]: expected adapter path", name)
			}
			p.Adapter, err = resolve(filepath.Dir(path), value.(string))
			if err != nil {
				return nil, err
			}
		} else {
			dir := map[string]string{"claude-code": "claude_code", "dsh": "dsh", "codex": "codex"}[name]
			if dir == "" {
				return nil, fmt.Errorf("[products.%s]: missing adapter", name)
			}
			exe, err := os.Executable()
			if err != nil {
				return nil, err
			}
			p.Adapter = filepath.Join(filepath.Dir(exe), "runtime/lib/python3.13/site-packages/harness_builder/products", dir)
		}
		s.Products[name] = p
	}
	return s, nil
}

func Load(path string) (*Site, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(path, raw)
}

func (p Product) Check() error {
	if p.Builtin {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(p.Adapter, "product.json"))
	if err != nil {
		return err
	}
	var desc struct {
		Launcher  string           `json:"launcher"`
		Harness   string           `json:"harness"`
		Developer string           `json:"developer"`
		API       string           `json:"api"`
		Settings  map[string]table `json:"settings"`
		Version   []string         `json:"version_command"`
	}
	if json.Unmarshal(raw, &desc) != nil || len(desc.Version) == 0 || desc.Settings == nil || desc.Harness == "" || !regular(filepath.Join(p.Adapter, desc.Launcher)) {
		return errors.New("invalid product.json or missing launcher")
	}
	start := filepath.Join(p.Adapter, desc.Harness, "start")
	if !regular(start) || syscall.Access(start, 1) != nil {
		return errors.New("missing or non-executable harness start")
	}
	if desc.Developer != "" && (!regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`).MatchString(desc.Developer) || !regular(filepath.Join(p.Adapter, desc.Developer))) {
		return errors.New("invalid developer launcher")
	}
	if desc.API != "" && desc.API != "messages" && desc.API != "responses" {
		return errors.New("invalid product API")
	}
	for _, spec := range desc.Settings {
		if _, ok := spec["request_path"].(string); !ok {
			return errors.New("invalid product setting")
		}
		if spec["type"] == "positive_integer" {
			continue
		}
		values, _ := spec["values"].([]any)
		if len(values) == 0 {
			return errors.New("invalid product values")
		}
		for _, v := range values {
			if !text(v) {
				return errors.New("invalid product value")
			}
		}
	}
	rel, ok := strings.CutPrefix(desc.Version[0], "/opt/hb/product/")
	if !ok || !filepath.IsLocal(rel) || strings.Contains("/"+rel+"/", "/../") {
		return errors.New("invalid version command")
	}
	program := filepath.Join(p.Path, rel)
	if !regular(program) || syscall.Access(program, 1) != nil {
		return fmt.Errorf("%s is missing or not executable", program)
	}
	return nil
}
