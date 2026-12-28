package executor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// MountPolicy is the host's approval for one role's mounts. Paths are host
// paths; they are resolved through symlinks before comparison.
type MountPolicy struct {
	// Home is the host HOME; empty uses os.UserHomeDir. HOME and its
	// ancestors can never be mounted.
	Home string
	// Protected roots (project root, state dir, ...) may not be mounted whole
	// or through an ancestor; approved subdirectories are fine.
	Protected []string
	// Hidden paths (hidden tests, private grading material) may not overlap a
	// mount in either direction.
	Hidden []string
	// WritableRoots hold per-run copies; a writable mount must lie strictly
	// inside one of them (copy-based workspace rule). Everything else is
	// read-only.
	WritableRoots []string
	// AllowedRoots, when set, bound every resolved source (symlink escape).
	AllowedRoots []string
}

var (
	dockerSockets   = []string{"/var/run/docker.sock", "/run/docker.sock"}
	runtimeSockets  = map[string]bool{"docker.sock": true, "containerd.sock": true, "podman.sock": true, "buildkitd.sock": true, "crio.sock": true}
	forbiddenTarget = []string{"/proc", "/sys", "/dev"}
	secretDirs      = map[string]bool{".ssh": true, ".gnupg": true, ".aws": true, ".azure": true, ".kube": true, ".docker": true, ".password-store": true, "gcloud": true}
	secretFiles     = map[string]bool{".netrc": true, ".git-credentials": true, ".npmrc": true, ".pypirc": true}
	secretPrefixes  = []string{"id_rsa", "id_dsa", "id_ecdsa", "id_ed25519"}
	secretSuffixes  = []string{".pem", ".key", ".p12", ".pfx"}
)

// within reports whether child equals parent or lies below it.
func within(child, parent string) bool {
	if parent == "/" {
		return strings.HasPrefix(child, "/")
	}
	return child == parent || strings.HasPrefix(child, parent+"/")
}

func resolve(p string) string {
	if p == "" {
		return ""
	}
	clean := filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(clean); err == nil {
		return r
	}
	return clean
}

func resolveAll(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p != "" {
			out = append(out, resolve(p))
		}
	}
	return out
}

func badChars(p string) bool { return strings.ContainsAny(p, ",\"\n\r\x00") }

func isSecretName(name string) bool {
	if secretDirs[name] || secretFiles[name] {
		return true
	}
	for _, p := range secretPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	for _, s := range secretSuffixes {
		if strings.HasSuffix(name, s) {
			return true
		}
	}
	return false
}

// hasSecret checks the path's components and the directory's top level
// (one level only; deeper trees are the caller's copy responsibility).
func hasSecret(src string) bool {
	for _, part := range strings.Split(src, "/") {
		if isSecretName(part) {
			return true
		}
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if isSecretName(e.Name()) {
			return true
		}
	}
	return false
}

// touchesDockerSocket refuses container-runtime sockets, directories that
// hold one at their top level, and ancestors of the standard socket paths.
func touchesDockerSocket(p string) bool {
	if runtimeSockets[filepath.Base(p)] {
		return true
	}
	if entries, err := os.ReadDir(p); err == nil {
		for _, e := range entries {
			if runtimeSockets[e.Name()] {
				return true
			}
		}
	}
	for _, s := range dockerSockets {
		if within(s, p) {
			return true
		}
	}
	return false
}

func checkTarget(t string) error {
	switch {
	case badChars(t):
		return fmt.Errorf("mount path %q has a forbidden character", t)
	case !filepath.IsAbs(t):
		return fmt.Errorf("mount target %q must be absolute", t)
	case filepath.Clean(t) != t || t == "/":
		return fmt.Errorf("mount target %q is not allowed", t)
	case runtimeSockets[filepath.Base(t)]:
		return fmt.Errorf("mount target %q is a docker socket", t)
	}
	for _, f := range forbiddenTarget {
		if within(t, f) {
			return fmt.Errorf("mount target %q is not allowed", t)
		}
	}
	return nil
}

// ValidateMounts checks mounts against the policy and returns them with
// sources resolved through symlinks. It never changes file permissions.
func ValidateMounts(mounts []Mount, p MountPolicy) ([]Mount, error) {
	home := p.Home
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil || h == "" {
			return nil, errors.New("executor: cannot determine host HOME for mount policy")
		}
		home = h
	}
	homes := []string{filepath.Clean(home), resolve(home)}
	protected, hidden := resolveAll(p.Protected), resolveAll(p.Hidden)
	writable, allowed := resolveAll(p.WritableRoots), resolveAll(p.AllowedRoots)
	seen := map[string]bool{}
	out := make([]Mount, 0, len(mounts))
	for _, m := range mounts {
		if err := checkTarget(m.Target); err != nil {
			return nil, fmt.Errorf("executor: %w", err)
		}
		if seen[m.Target] {
			return nil, fmt.Errorf("executor: duplicate mount target %q", m.Target)
		}
		seen[m.Target] = true
		src, err := checkSource(m, homes, protected, hidden, writable, allowed)
		if err != nil {
			return nil, fmt.Errorf("executor: %w", err)
		}
		out = append(out, Mount{Source: src, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	return out, nil
}

func checkSource(m Mount, homes, protected, hidden, writable, allowed []string) (string, error) {
	if badChars(m.Source) {
		return "", fmt.Errorf("mount path %q has a forbidden character", m.Source)
	}
	if !filepath.IsAbs(m.Source) {
		return "", fmt.Errorf("mount source %q must be absolute", m.Source)
	}
	clean := filepath.Clean(m.Source)
	src, err := filepath.EvalSymlinks(clean)
	for _, cand := range []string{clean, src} {
		if cand == "" {
			continue
		}
		for _, h := range homes {
			if within(h, cand) {
				return "", fmt.Errorf("mount source %q is the host home or its ancestor", m.Source)
			}
		}
		if touchesDockerSocket(cand) {
			return "", fmt.Errorf("mount source %q exposes the docker socket", m.Source)
		}
	}
	if err != nil {
		return "", fmt.Errorf("mount source %q does not exist: %v", m.Source, err)
	}
	if badChars(src) {
		return "", fmt.Errorf("mount path %q has a forbidden character", src)
	}
	if hasSecret(src) {
		return "", fmt.Errorf("mount source %q may expose a private key", m.Source)
	}
	for _, p := range protected {
		if within(p, src) {
			return "", fmt.Errorf("mount source %q covers protected directory %q", m.Source, p)
		}
	}
	for _, h := range hidden {
		if within(h, src) || within(src, h) {
			return "", fmt.Errorf("mount source %q overlaps hidden material", m.Source)
		}
	}
	if len(allowed) > 0 && !anyWithin(src, allowed, false) {
		return "", fmt.Errorf("mount source %q resolves outside approved roots", m.Source)
	}
	if !m.ReadOnly && !anyWithin(src, writable, true) {
		return "", fmt.Errorf("writable mount %q must be a per-run copy inside a writable root", m.Source)
	}
	return src, nil
}

func anyWithin(src string, roots []string, strict bool) bool {
	for _, r := range roots {
		if within(src, r) && (!strict || src != r) {
			return true
		}
	}
	return false
}
