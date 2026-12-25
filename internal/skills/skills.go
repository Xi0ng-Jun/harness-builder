// Package skills validates Agent Skills directories (SKILL.md + scripts/ +
// references/ + assets/) and manages HB's sidecar skill registry without
// polluting the skill directories themselves (docs/io-contract.md §3.4, §6).
package skills

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"

	"harness-builder/internal/identity"
)

type Object = map[string]any

const maxSkillMarkdownBytes = 128 * 1024

var (
	namePattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	secretSKPattern   = regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{12,}`)
	secretBearPattern = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._\-+/=]{12,}`)
)

// Discovered describes one validated Agent Skills directory found on disk.
type Discovered struct {
	Name         string
	Description  string
	Dir          string
	Hash         string // 64-hex identity.Tree digest
	Origin       string
	Dependencies []string
	Scope        Object
	Evidence     []Object
}

// ValidName reports whether name is a valid Agent Skills identifier slug.
func ValidName(name string) bool {
	return namePattern.MatchString(name)
}

// SanitizeName converts a directory basename into a candidate skill slug.
func SanitizeName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			lastDash = false
		case r == '-' || r == '_' || r == '.' || r == ' ':
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 64 {
		out = strings.Trim(out[:64], "-")
	}
	return out
}

func PathWithoutLinks(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("expected a skill directory without links")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	current := string(filepath.Separator)
	trimmed := strings.TrimPrefix(abs, current)
	for _, part := range strings.Split(trimmed, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("skill path must not contain symbolic links")
		}
	}
	return abs, nil
}

func ExcludedName(base string) bool {
	lower := strings.ToLower(base)
	if lower == ".env" || strings.HasPrefix(lower, ".env.") || strings.HasSuffix(lower, ".env") ||
		lower == "site.toml" || lower == "id_rsa" || lower == "id_ed25519" {
		return true
	}
	trimmed := strings.TrimLeft(lower, ".")
	if strings.HasPrefix(trimmed, "auth") || strings.HasPrefix(trimmed, "credentials") || strings.HasPrefix(trimmed, "oauth") {
		return true
	}
	for _, needle := range []string{"credential", "token", "secret", "password", "passwd", "apikey", "api_key", "api-key", "private_key", "private-key"} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// ValidateDir verifies that dir is an unlinked Agent Skills folder containing
// SKILL.md, ordinary files only, and no credentials or embedded secrets.
func ValidateDir(dir string) (hash, fmName, desc string, err error) {
	clean, err := PathWithoutLinks(dir)
	if err != nil {
		return "", "", "", err
	}
	info, err := os.Lstat(clean)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", "", "", errors.New("skill must be a real directory without links")
	}
	err = filepath.WalkDir(clean, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == clean {
			return nil
		}
		name := d.Name()
		if name == ".git" || name == "__pycache__" {
			return fmt.Errorf("exclude %s from skill directory", name)
		}
		if ExcludedName(name) {
			return fmt.Errorf("exclude credential file %s from skill directory", name)
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errors.New("skill directory must not contain symbolic links")
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return errors.New("skill directory must not contain symbolic links")
		}
		if fi.IsDir() {
			return nil
		}
		if !fi.Mode().IsRegular() {
			return errors.New("skill directory must contain only ordinary files")
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
			return errors.New("skill directory must contain only unlinked files")
		}
		if fi.Size() <= 512*1024 {
			raw, rerr := readRegular(p, 512*1024)
			if rerr != nil {
				return rerr
			}
			if utf8.Valid(raw) {
				text := string(raw)
				if secretSKPattern.MatchString(text) || secretBearPattern.MatchString(text) {
					return fmt.Errorf("skill file %s contains an embedded secret token", name)
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", "", "", err
	}
	skillMD := filepath.Join(clean, "SKILL.md")
	raw, err := readRegular(skillMD, maxSkillMarkdownBytes+1)
	if err != nil {
		return "", "", "", errors.New("skill directory must contain a regular SKILL.md")
	}
	if len(raw) > maxSkillMarkdownBytes || len(bytes.TrimSpace(raw)) == 0 || !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return "", "", "", errors.New("SKILL.md must be non-empty UTF-8 text up to 128 KiB")
	}
	fmName, desc = parseFrontmatter(string(raw))
	hash, err = identity.Tree(clean)
	if err != nil {
		return "", "", "", err
	}
	return hash, fmName, desc, nil
}

// Discover locates one or more Agent Skills directories under path. path may
// either be a skill directory itself (containing SKILL.md) or a parent folder
// whose immediate subdirectories contain SKILL.md (such as an exported skill
// bundle containing <name>/ and a sidecar skill.json).
func Discover(path string) ([]Discovered, error) {
	clean, err := PathWithoutLinks(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(clean)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("expected a real skill directory")
	}
	if _, err := os.Lstat(filepath.Join(clean, "SKILL.md")); err == nil {
		item, err := discoverOne(clean, filepath.Dir(clean), true)
		if err != nil {
			return nil, err
		}
		return []Discovered{item}, nil
	}
	entries, err := os.ReadDir(clean)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	candidates := []string{}
	for _, e := range entries {
		if !e.IsDir() || e.Type()&os.ModeSymlink != 0 || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		sub := filepath.Join(clean, e.Name())
		if _, serr := os.Lstat(filepath.Join(sub, "SKILL.md")); serr == nil {
			candidates = append(candidates, sub)
		}
	}
	if len(candidates) == 0 {
		return nil, errors.New("no Agent Skills directory found (missing SKILL.md)")
	}
	out := make([]Discovered, 0, len(candidates))
	seen := map[string]bool{}
	for _, sub := range candidates {
		item, err := discoverOne(sub, clean, len(candidates) == 1)
		if err != nil {
			return nil, err
		}
		if seen[item.Name] {
			return nil, fmt.Errorf("duplicate skill name %q", item.Name)
		}
		seen[item.Name] = true
		out = append(out, item)
	}
	return out, nil
}

func discoverOne(skillDir, parentDir string, allowSingleSidecar bool) (Discovered, error) {
	hash, fmName, desc, err := ValidateDir(skillDir)
	if err != nil {
		return Discovered{}, err
	}
	name := SanitizeName(filepath.Base(skillDir))
	if ValidName(fmName) {
		name = fmName
	}
	sidecar := readSidecarMeta(parentDir, filepath.Base(skillDir), name, allowSingleSidecar)
	if sidecar != nil {
		if sName, _ := sidecar["name"].(string); ValidName(sName) {
			name = sName
		}
		if desc == "" {
			desc, _ = sidecar["description"].(string)
		}
	}
	if !ValidName(name) {
		return Discovered{}, fmt.Errorf("cannot derive a valid skill name from %s", filepath.Base(skillDir))
	}
	d := Discovered{
		Name:        name,
		Description: desc,
		Dir:         skillDir,
		Hash:        hash,
		Origin:      skillDir,
	}
	if sidecar != nil {
		if orig, ok := sidecar["origin"].(map[string]any); ok {
			if exp, _ := orig["experiment"].(string); exp != "" {
				d.Origin = "experiment:" + exp
			}
		} else if origStr, ok := sidecar["origin"].(string); ok && origStr != "" {
			d.Origin = origStr
		}
		if rawDeps, ok := sidecar["dependencies"].([]any); ok {
			for _, item := range rawDeps {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					d.Dependencies = append(d.Dependencies, strings.TrimSpace(s))
				}
			}
		}
		if sc, ok := sidecar["scope"].(map[string]any); ok {
			d.Scope = sc
		}
		if rawEv, ok := sidecar["evidence"].([]any); ok {
			for _, item := range rawEv {
				if m, ok := item.(map[string]any); ok {
					d.Evidence = append(d.Evidence, m)
				}
			}
		}
	}
	return d, nil
}

func readSidecarMeta(parentDir, folderName, skillName string, allowSingle bool) Object {
	probes := []string{
		filepath.Join(parentDir, folderName+".json"),
		filepath.Join(parentDir, skillName+".json"),
		filepath.Join(parentDir, "assets", "skills", skillName+".json"),
	}
	if allowSingle {
		probes = append([]string{filepath.Join(parentDir, "skill.json")}, probes...)
	}
	for _, p := range probes {
		raw, err := readRegular(p, 256*1024)
		if err != nil {
			continue
		}
		var obj Object
		if json.Unmarshal(raw, &obj) == nil && obj != nil {
			return obj
		}
	}
	return nil
}

func parseFrontmatter(text string) (name, desc string) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if len(lines) < 3 || strings.TrimSpace(lines[0]) != "---" {
		return "", ""
	}
	for _, line := range lines[1:] {
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" {
			break
		}
		k, v, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch k {
		case "name":
			name = v
		case "description":
			desc = v
		}
	}
	return name, desc
}

func readRegular(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular file")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
		return nil, errors.New("expected an unlinked regular file")
	}
	return io.ReadAll(io.LimitReader(f, limit))
}
