package productinstall

import (
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
)

var proxyVars = []string{
	"http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY",
	"no_proxy", "NO_PROXY",
	"NODE_TLS_REJECT_UNAUTHORIZED", "npm_config_strict_ssl",
}

var secretProxyVars = []string{
	"http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY",
}

var (
	userinfoRe = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)([^/@\s]+)@`)
	bearerRe   = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*bearer\s+|bearer\s+)[^\s"',;]+`)
	authTokRe  = regexp.MustCompile(`(?i)(_?auth(?:_?token)?\s*[:=]\s*)[^\s"',;]+`)
	tokenRe    = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|ghp_[A-Za-z0-9]{12,}|gho_[A-Za-z0-9]{12,}|npm_[A-Za-z0-9]{12,}|AKIA[0-9A-Z]{16})\b`)
)

func envToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			m[k] = v
		}
	}
	return m
}

func isSecretEnvKey(key string) bool {
	u := strings.ToUpper(key)
	for _, marker := range []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "API_KEY", "AUTH", "CREDENTIAL", "PRIVATE_KEY"} {
		if strings.Contains(u, marker) {
			return true
		}
	}
	for _, prefix := range []string{"ANTHROPIC_", "OPENAI_", "DEEPSEEK_", "AWS_", "GH_", "GITHUB_", "NPM_TOKEN", "NODE_AUTH"} {
		if strings.HasPrefix(u, prefix) {
			return true
		}
	}
	return false
}

// Scrub redacts proxy credentials, secret environment values, URL userinfo, and
// common token patterns from text.
func Scrub(text string, env []string) string {
	if text == "" {
		return text
	}
	m := envToMap(env)
	seen := make(map[string]struct{})
	add := func(s string) {
		if len(s) >= 3 {
			seen[s] = struct{}{}
		}
	}
	for _, k := range secretProxyVars {
		val := m[k]
		if val == "" {
			continue
		}
		add(val)
		if u, err := url.Parse(val); err == nil && u.User != nil {
			add(u.User.Username())
			if pw, ok := u.User.Password(); ok {
				add(pw)
			}
		}
	}
	for k, v := range m {
		if len(v) >= 4 && isSecretEnvKey(k) {
			add(v)
		}
	}
	secrets := make([]string, 0, len(seen))
	for s := range seen {
		secrets = append(secrets, s)
	}
	sort.Slice(secrets, func(i, j int) bool {
		return len(secrets[i]) > len(secrets[j])
	})
	out := text
	for _, s := range secrets {
		out = strings.ReplaceAll(out, s, "<redacted>")
	}
	out = userinfoRe.ReplaceAllString(out, "${1}***@")
	out = bearerRe.ReplaceAllString(out, "${1}<redacted>")
	out = authTokRe.ReplaceAllString(out, "${1}<redacted>")
	out = tokenRe.ReplaceAllString(out, "<redacted>")
	return out
}

func safePATH(env map[string]string) string {
	raw := env["PATH"]
	if raw == "" {
		return "/usr/local/bin:/usr/bin:/bin"
	}
	var kept []string
	for _, dir := range strings.Split(raw, string(os.PathListSeparator)) {
		if dir == "" || dir == "." {
			continue
		}
		kept = append(kept, dir)
	}
	if len(kept) == 0 {
		return "/usr/local/bin:/usr/bin:/bin"
	}
	return strings.Join(kept, string(os.PathListSeparator))
}

func scrubbedNPMClientEnv(src map[string]string, home, cache string) []string {
	out := map[string]string{
		"PATH":             safePATH(src),
		"HOME":             home,
		"TMPDIR":           home,
		"npm_config_cache": cache,
		"npm_config_audit": "false",
		"npm_config_fund":  "false",
	}
	for _, k := range []string{"LANG", "LC_ALL", "LC_CTYPE", "SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "npm_config_registry"} {
		if v := src[k]; v != "" {
			out[k] = v
		}
	}
	for _, k := range proxyVars {
		if v, ok := src[k]; ok {
			out[k] = v
		}
	}
	if src["NODE_TLS_REJECT_UNAUTHORIZED"] == "0" {
		out["npm_config_strict_ssl"] = "false"
	}
	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	list := make([]string, 0, len(keys))
	for _, k := range keys {
		list = append(list, k+"="+out[k])
	}
	return list
}
