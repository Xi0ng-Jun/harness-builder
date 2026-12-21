package site

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

type Options struct {
	Local, Apply                bool
	Site, Key, URL, Model, Auth string
}

func publish(path string, raw []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".hb-site-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(raw); err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	// Link a complete file without replacing another concurrent writer's site.
	return os.Link(tmp.Name(), path)
}

func (o Options) draft() ([]byte, error) {
	if o.Key == "" {
		o.Key = "ANTHROPIC_AUTH_TOKEN"
	}
	if o.URL == "" {
		o.URL = "ANTHROPIC_BASE_URL"
	}
	if o.Auth == "" {
		o.Auth = "x-api-key"
	}
	if !variable.MatchString(o.Key) || !variable.MatchString(o.URL) || o.Key == o.URL {
		return nil, errors.New("Give distinct environment variable names, not credentials.")
	}
	data := table{"backend": Backend, "reserve_seconds": 1, "stop_grace_seconds": 10,
		"developer": table{"args": []string{}}, "products": table{"portable": table{"builtin": true}},
		"models": table{"upstream_url": "${" + o.URL + "}", "upstream_key_env": o.Key, "auth": o.Auth}}
	if o.Model != "" {
		data["default_model"] = o.Model
	}
	return toml.Marshal(data)
}

func (o Options) conflicts(s *Site) bool {
	m := s.Models
	header, prefix := "x-api-key", ""
	if h, ok := m["upstream_auth_header"].(string); ok {
		header = h
	}
	if p, ok := m["upstream_auth_prefix"].(string); ok {
		prefix = p
	}
	return o.Model != "" && o.Model != s.DefaultModel || o.Key != "" && o.Key != m["upstream_key_env"] ||
		o.URL != "" && "${"+o.URL+"}" != m["upstream_url"] ||
		o.Auth == "bearer" && (header != "authorization" || prefix != "Bearer ") || o.Auth == "x-api-key" && (header != "x-api-key" || prefix != "")
}

func (o Options) confirmation() []string {
	cmd := []string{"hb-host", "prepare"}
	if o.Local {
		cmd = append(cmd, "--local")
	}
	cmd = append(cmd, "--apply")
	for _, item := range []struct{ flag, value string }{{"--key-env", o.Key}, {"--url-env", o.URL}, {"--auth", o.Auth}, {"--model", o.Model}} {
		if item.value != "" {
			cmd = append(cmd, item.flag, item.value)
		}
	}
	return cmd
}

func issue(code, path, message string, user bool) table {
	return table{"code": code, "path": path, "message": message, "requires_user": user}
}

func host() table {
	kernel, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	exe, _ := os.Executable()
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x86_64"
	}
	return table{"system": "Linux", "arch": arch, "kernel": strings.TrimSpace(string(kernel)), "libc": "static", "python": nil, "executable": exe, "isolation": false, "network": "host"}
}

func Prepare(root string, o Options) (table, error) {
	path, found, err := Find(root, o.Site, o.Local)
	if err != nil {
		return nil, err
	}
	raw, err := o.draft()
	if err != nil {
		return nil, err
	}
	if found {
		raw, err = os.ReadFile(path)
		if err != nil {
			return nil, err
		}
	}
	s, err := Parse(path, raw)
	if err != nil {
		return nil, err
	}
	if found && o.conflicts(s) {
		return nil, fmt.Errorf("SITE_CONFLICT: %s differs. Use --local in a fresh directory.", path)
	}
	issues, rows := []table{}, []table{}
	names := make([]string, 0, len(s.Products))
	for name := range s.Products {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		p := s.Products[name]
		action := "reuse"
		if err = p.Check(); err != nil {
			issues = append(issues, issue("PRODUCT_INVALID", "products."+name+".path", err.Error(), false))
			action = "invalid"
		}
		rows = append(rows, table{"name": name, "path": p.Path, "action": action})
	}
	action := "connect"
	if regular(filepath.Join(root, "project.toml")) {
		action = "plan"
	}
	cmd := []string{"hb-host"}
	if o.Site != "" {
		cmd = append(cmd, "--site", path)
	}
	cmd = append(cmd, action)
	created := false
	switch {
	case len(issues) > 0:
		action, cmd = "resolve_issues", nil
	case !found && o.Apply:
		if err = publish(path, raw); err != nil {
			return nil, err
		}
		created = true
	case !found:
		action, cmd = "confirm_site", o.confirmation()
		issues = append(issues, issue("SITE_REQUIRED", path, "Register the bundled native runtime.", true))
	}
	key := s.Models["upstream_key_env"].(string)
	address := s.Models["upstream_url"].(string)
	var urlEnv any
	if strings.HasPrefix(address, "${") && strings.HasSuffix(address, "}") {
		urlEnv = address[2 : len(address)-1]
	}
	return table{"stage": "prepare", "site": path, "created": created, "ready": len(issues) == 0, "issues": issues, "next_action": action,
		"backend": Backend, "isolation": false, "warning": Warning, "host": host(), "default_model": s.Raw["default_model"], "next_command": cmd, "products": rows,
		"key_env": key, "key_configured": os.Getenv(key) != "", "url_env": urlEnv, "url_configured": URLConfigured(address)}, nil
}

var plain = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func Describe(data table) string {
	lines := []string{"Site: " + data["site"].(string), Warning}
	if data["created"] == true {
		lines[0] += " (created)"
	}
	for _, row := range data["products"].([]table) {
		lines = append(lines, fmt.Sprintf("%s: %s at %s", row["action"], row["name"], row["path"]))
	}
	key, address, status := "missing", "service address", "missing or invalid"
	if data["key_configured"] == true {
		key = "configured"
	}
	if name, ok := data["url_env"].(string); ok {
		address = "$" + name
	}
	if data["url_configured"] == true {
		status = "configured"
	}
	lines = append(lines, fmt.Sprintf("Model key $%s: %s; %s: %s (not probed)", data["key_env"], key, address, status))
	for _, row := range data["issues"].([]table) {
		lines = append(lines, row["message"].(string))
	}
	if model, ok := data["default_model"].(string); ok {
		lines = append(lines, "Guided setup model: "+model)
	}
	if cmd := data["next_command"].([]string); len(cmd) > 0 {
		var quoted []string
		for _, arg := range cmd {
			if !plain.MatchString(arg) {
				arg = "'" + strings.ReplaceAll(arg, "'", `'"'"'`) + "'"
			}
			quoted = append(quoted, arg)
		}
		lines = append(lines, "Next: "+strings.Join(quoted, " "))
	}
	return strings.Join(lines, "\n")
}
