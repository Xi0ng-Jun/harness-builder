// Package intake runs host-side interactive intake sessions behind a local
// metered gateway with strict environment scrubbing and terminal restoration.
package intake

import (
	"errors"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"harness-builder/internal/plan"
)

const (
	// DefaultRequests caps model calls during an interactive intake session.
	DefaultRequests = 40
	// DefaultTimeLimit bounds the interactive intake session duration.
	DefaultTimeLimit = "30m"
	defaultRequest   = "Help me adapt this project for automatic optimization. Ask me about missing decisions."
)

// ErrExpired is returned when the interactive intake deadline elapses.
var ErrExpired = errors.New("intake timed out")

// Options configures RunInteractive.
type Options struct {
	Dir          string
	Site         string
	Model        string
	Request      string
	TimeLimit    string
	Requests     int
	Instructions string
	Command      []string // optional launcher override (primarily for tests)
	ExtraArgs    []string
	Stdin        *os.File
	Stdout       *os.File
	Stderr       *os.File
	Env          []string
	SkipConfirm  bool
	Now          func() time.Time
}

var (
	envExpansion = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)
	allowedEnv   = []string{
		"HOME", "USER", "LOGNAME", "SHELL", "LANG", "LC_ALL", "LC_CTYPE",
		"TERM", "COLORTERM", "TMPDIR", "TZ", "XDG_RUNTIME_DIR", "PATH",
	}
	secretNames = []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "OPENAI_API_KEY", "DEEPSEEK_API_KEY",
	}
)

func envMap(raw []string) map[string]string {
	if raw == nil {
		raw = os.Environ()
	}
	out := make(map[string]string, len(raw))
	for _, entry := range raw {
		k, v, ok := strings.Cut(entry, "=")
		if ok && k != "" {
			out[k] = v
		}
	}
	return out
}

func expandURL(address string, env map[string]string) (string, error) {
	problem := ""
	expanded := envExpansion.ReplaceAllStringFunc(address, func(match string) string {
		parts := envExpansion.FindStringSubmatch(match)
		if value, found := env[parts[1]]; found {
			return value
		}
		if parts[2] == "" && problem == "" {
			problem = "environment variable " + parts[1] + " is not set"
		}
		return parts[3]
	})
	if problem != "" {
		return "", errors.New(problem)
	}
	u, err := url.Parse(expanded)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return "", errors.New("upstream_url is not an http(s):// address without credentials")
	}
	return expanded, nil
}

func secretEnvSet(models map[string]any) map[string]bool {
	drop := map[string]bool{}
	for _, k := range secretNames {
		drop[k] = true
	}
	for _, k := range []string{"upstream_key_env", "developer_upstream_key_env"} {
		if name, ok := models[k].(string); ok && name != "" {
			drop[name] = true
		}
	}
	return drop
}

func buildChildEnv(parent map[string]string, models map[string]any, gwURL, token, model, sitePath, configDir string, deadline int64) []string {
	drop := secretEnvSet(models)
	child := make(map[string]string, len(allowedEnv)+12)
	for _, name := range allowedEnv {
		if strings.HasPrefix(name, "HB_EXAM_") || strings.HasPrefix(name, "DOCKER_") || drop[name] {
			continue
		}
		if val, ok := parent[name]; ok {
			child[name] = val
		}
	}
	child["ANTHROPIC_BASE_URL"] = gwURL
	child["ANTHROPIC_AUTH_TOKEN"] = token
	child["ANTHROPIC_MODEL"] = model
	child["HB_MODEL"] = model
	child["CLAUDE_CONFIG_DIR"] = configDir
	child["DISABLE_NON_ESSENTIAL_MODEL_CALLS"] = "1"
	child["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"] = "1"
	child["DISABLE_AUTOUPDATER"] = "1"
	child["NO_PROXY"] = "localhost,127.0.0.1,::1"
	child["HB_SITE"] = sitePath
	child["HB_INTAKE_DEADLINE"] = strconv.FormatInt(deadline, 10)
	env := make([]string, 0, len(child))
	for k, v := range child {
		env = append(env, k+"="+v)
	}
	slices.Sort(env)
	return env
}

func parseLimit(s string) (time.Duration, error) {
	if s == "" {
		s = DefaultTimeLimit
	}
	secs, err := plan.Duration(s)
	if err != nil {
		return 0, err
	}
	return time.Duration(secs) * time.Second, nil
}
