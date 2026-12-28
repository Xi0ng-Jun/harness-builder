package benchmark

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"harness-builder/internal/identity"
)

// Submission layout: manifest.json plus immutable content/.
const (
	SubmissionManifestFile = "manifest.json"
	submissionContent      = "content"
)

// SubmissionManifest records a host-captured submission. The agent never
// reports its own diff; Capture computes it and proves it by replay.
type SubmissionManifest struct {
	Schema      int            `json:"schema"`
	Spec        SubmissionSpec `json:"spec"`
	BaseHash    string         `json:"base_hash"`
	Empty       bool           `json:"empty"`
	Changes     []Change       `json:"changes"`
	FileCount   int            `json:"file_count"`
	Bytes       int64          `json:"bytes"`
	ContentHash string         `json:"content_hash"`
	ResultHash  string         `json:"result_hash"`
	Violation   *Violation     `json:"violation"`
	Digest      string         `json:"digest"`
}

// Change is one entry of the submission. Op is add, modify or delete for
// patches and put for file/tree submissions; Type is file, dir or symlink.
type Change struct {
	Path       string `json:"path"`
	Op         string `json:"op"`
	Type       string `json:"type"`
	Digest     string `json:"digest,omitempty"`
	Executable bool   `json:"executable,omitempty"`
	Size       int64  `json:"size,omitempty"`
	Target     string `json:"target,omitempty"`
}

// Violation is a pre-agreed submission rule breach. The submission is kept
// whole-or-nothing: no content is stored and nothing is scored.
type Violation struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
	Limit  int64  `json:"limit"`
	Actual int64  `json:"actual"`
}

// SubmissionError refuses content that cannot be represented losslessly
// (FIFOs, sockets, devices, hardlinks, unauthorized symlinks).
type SubmissionError struct {
	Code, Path, Detail string
}

func (e *SubmissionError) Error() string {
	return fmt.Sprintf("SUBMISSION_%s: %s: %s", e.Code, e.Path, e.Detail)
}

type entry struct {
	Type   string
	Digest string
	Exec   bool
	Size   int64
	Target string
}

// scan collects entries of root restricted to scopes (nil: everything).
// strict applies submission rules; otherwise links are recorded as-is.
func scan(root string, scopes []string, policy string, strict bool) (map[string]entry, error) {
	out := map[string]entry{}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	refuse := func(code, rel, detail string) error { return &SubmissionError{Code: code, Path: rel, Detail: detail} }
	visit := func(path string, d fs.DirEntry) error {
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." {
			return err
		}
		if !utf8.ValidString(rel) {
			return refuse("PATH", rel, "non-UTF-8 name")
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch mode := info.Mode(); {
		case mode.IsDir():
			out[rel] = entry{Type: "dir"}
		case mode.IsRegular():
			if strict && info.Sys().(*syscall.Stat_t).Nlink != 1 {
				return refuse("HARDLINK", rel, "hard-linked files are refused")
			}
			sum, err := identity.File(path)
			if err != nil {
				return err
			}
			out[rel] = entry{Type: "file", Digest: sum, Exec: mode.Perm()&0o111 != 0, Size: info.Size()}
		case mode&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if strict {
				resolved := filepath.Join(filepath.Dir(rel), target)
				if policy != "local" || filepath.IsAbs(target) || !filepath.IsLocal(resolved) || !utf8.ValidString(target) {
					return refuse("SYMLINK", rel, "symlinks need symlink_policy = \"local\" and a target inside the workspace")
				}
				// The text may look local while a chain of links escapes:
				// resolve the real path and require it inside the workspace.
				real, err := filepath.EvalSymlinks(path)
				if err != nil || !within(realRoot, real) {
					return refuse("SYMLINK", rel, "symlink is dangling or resolves outside the workspace")
				}
			}
			out[rel] = entry{Type: "symlink", Target: target}
		default:
			return refuse("SPECIAL", rel, "FIFOs, sockets and devices are refused")
		}
		return nil
	}
	if scopes == nil {
		scopes = []string{"."}
	}
	for _, scope := range scopes {
		start := filepath.Join(root, scope)
		// No symlink may appear on the way into a scope.
		for p := filepath.Dir(start); within(root, p) && p != root; p = filepath.Dir(p) {
			if info, err := os.Lstat(p); err == nil && info.Mode()&fs.ModeSymlink != 0 {
				return nil, refuse("SYMLINK", scope, "scope crosses a symlink")
			}
		}
		if _, err := os.Lstat(start); errors.Is(err, os.ErrNotExist) {
			continue
		}
		err := filepath.WalkDir(start, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Name() == "__pycache__" && path != root {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			return visit(path, d)
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Capture seals the difference between a clean baseline and the final
// workspace into destDir (which must not exist).
func Capture(baseDir, workDir, destDir string, spec SubmissionSpec, expectedBaseHash string) (*SubmissionManifest, error) {
	if err := spec.Validate(); err != nil {
		return nil, fmt.Errorf("SUBMISSION_SPEC: %w", err)
	}
	if got, err := identity.Tree(baseDir); err != nil || got != expectedBaseHash {
		return nil, fmt.Errorf("SUBMISSION_BASE_MISMATCH: baseline tree %s does not match the locked hash (%v)", got, err)
	}
	if spec.SymlinkPolicy == "" {
		spec.SymlinkPolicy = "refuse"
	}
	var scopes []string
	if len(spec.Paths) > 0 {
		scopes = spec.Paths
	}
	work, err := scan(workDir, scopes, spec.SymlinkPolicy, true)
	if err != nil {
		return nil, err
	}
	m := &SubmissionManifest{Schema: 1, Spec: spec, BaseHash: expectedBaseHash, Changes: []Change{}}
	if spec.Kind == "patch" {
		base, err := scan(baseDir, scopes, "", false)
		if err != nil {
			return nil, err
		}
		m.Changes = diffEntries(base, work)
	} else {
		for _, rel := range slices.Sorted(mapKeys(work)) {
			e := work[rel]
			if spec.Kind == "file" && e.Type == "dir" {
				return nil, &SubmissionError{Code: "KIND", Path: rel, Detail: "file submissions accept regular files only"}
			}
			m.Changes = append(m.Changes, changeOf(rel, "put", e))
		}
	}
	for _, c := range m.Changes {
		if c.Type == "file" && c.Op != "delete" {
			m.FileCount++
			m.Bytes += c.Size
		}
	}
	m.Empty = !slices.ContainsFunc(m.Changes, func(c Change) bool { return c.Type != "dir" || spec.Kind == "patch" })
	switch {
	case m.Bytes > spec.MaxBytes:
		m.Violation = &Violation{Code: "MAX_BYTES", Detail: "submission exceeds max_bytes", Limit: spec.MaxBytes, Actual: m.Bytes}
	case int64(m.FileCount) > int64(spec.MaxFiles):
		m.Violation = &Violation{Code: "MAX_FILES", Detail: "submission exceeds max_files", Limit: int64(spec.MaxFiles), Actual: int64(m.FileCount)}
	}
	if m.Violation != nil {
		m.Changes, m.Empty = []Change{}, false
	}
	return m, storeSubmission(baseDir, workDir, destDir, m)
}

func changeOf(rel, op string, e entry) Change {
	return Change{Path: rel, Op: op, Type: e.Type, Digest: e.Digest, Executable: e.Exec, Size: e.Size, Target: e.Target}
}

func mapKeys[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// diffEntries orders deletions deepest-first, then additions parent-first.
func diffEntries(base, work map[string]entry) []Change {
	var dels, adds []Change
	for rel, b := range base {
		w, ok := work[rel]
		switch {
		case !ok || w.Type != b.Type:
			dels = append(dels, changeOf(rel, "delete", entry{Type: b.Type}))
			if ok {
				adds = append(adds, changeOf(rel, "add", w))
			}
		case w != b && w.Type != "dir":
			adds = append(adds, changeOf(rel, "modify", w))
		}
	}
	for rel, w := range work {
		if _, ok := base[rel]; !ok {
			adds = append(adds, changeOf(rel, "add", w))
		}
	}
	depth := func(p string) int { return strings.Count(p, "/") }
	slices.SortFunc(dels, func(a, b Change) int {
		if d := depth(b.Path) - depth(a.Path); d != 0 {
			return d
		}
		return strings.Compare(a.Path, b.Path)
	})
	slices.SortFunc(adds, func(a, b Change) int {
		if d := depth(a.Path) - depth(b.Path); d != 0 {
			return d
		}
		return strings.Compare(a.Path, b.Path)
	})
	return append(dels, adds...)
}

// storeSubmission copies content, proves it by replay onto a fresh copy of
// the baseline, then seals manifest.json and content/ at destDir.
func storeSubmission(baseDir, workDir, destDir string, m *SubmissionManifest) error {
	tmp, commit, abort, err := stageDir(destDir)
	if err != nil {
		return err
	}
	defer abort()
	content := filepath.Join(tmp, submissionContent)
	if err := os.Mkdir(content, 0o755); err != nil {
		return err
	}
	for _, c := range m.Changes {
		if c.Type != "file" || c.Op == "delete" {
			continue
		}
		dst := filepath.Join(content, c.Path)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := copyFile(filepath.Join(workDir, c.Path), dst); err != nil {
			return err
		}
		if sum, err := identity.File(dst); err != nil || sum != c.Digest {
			return &SubmissionError{Code: "WORKSPACE_CHANGED", Path: c.Path, Detail: "file changed during capture"}
		}
	}
	if m.ContentHash, err = identity.Tree(content); err != nil {
		return err
	}
	if m.Violation == nil {
		replay, err := os.MkdirTemp("", "hb-submission-replay-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(replay)
		target := filepath.Join(replay, "ws")
		if err := applyTo(baseDir, content, target, m); err != nil {
			return err
		}
		if m.ResultHash, err = identity.Tree(target); err != nil {
			return err
		}
		if m.Spec.Kind == "patch" {
			if err := samePatchResult(target, workDir, m.Spec); err != nil {
				return err
			}
		}
	}
	if m.Digest, err = manifestDigest(m); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmp, SubmissionManifestFile), append(raw, '\n'), 0o644); err != nil {
		return err
	}
	_, err = commit()
	return err
}

// samePatchResult asserts the replayed tree equals the final workspace.
func samePatchResult(replayed, workDir string, spec SubmissionSpec) error {
	if len(spec.Paths) == 0 {
		a, errA := identity.Tree(replayed)
		b, errB := identity.Tree(workDir)
		if errA != nil || errB != nil || a != b {
			return &SubmissionError{Code: "REPLAY_MISMATCH", Path: ".", Detail: "patch replay does not reproduce the workspace"}
		}
		return nil
	}
	a, errA := scan(replayed, spec.Paths, "local", false)
	b, errB := scan(workDir, spec.Paths, "local", false)
	if errA != nil || errB != nil || len(a) != len(b) {
		return &SubmissionError{Code: "REPLAY_MISMATCH", Path: ".", Detail: "patch replay does not reproduce the workspace"}
	}
	for k, v := range a {
		if b[k] != v {
			return &SubmissionError{Code: "REPLAY_MISMATCH", Path: k, Detail: "patch replay differs"}
		}
	}
	return nil
}

func manifestDigest(m *SubmissionManifest) (string, error) {
	c := *m
	c.Digest = ""
	return digestOf(c)
}

// ReadSubmission loads and verifies a sealed submission directory.
func ReadSubmission(submissionDir string) (*SubmissionManifest, error) {
	raw, err := os.ReadFile(filepath.Join(submissionDir, SubmissionManifestFile))
	if err != nil {
		return nil, fmt.Errorf("SUBMISSION_INVALID: %w", err)
	}
	if _, err := identity.Decode(raw); err != nil {
		return nil, fmt.Errorf("SUBMISSION_INVALID: %w", err)
	}
	var m SubmissionManifest
	if err := strictJSON(raw, &m); err != nil {
		return nil, fmt.Errorf("SUBMISSION_INVALID: %w", err)
	}
	if want, err := manifestDigest(&m); err != nil || want != m.Digest || m.Schema != 1 {
		return nil, errors.New("SUBMISSION_INVALID: manifest digest mismatch")
	}
	if err := m.Spec.Validate(); err != nil {
		return nil, fmt.Errorf("SUBMISSION_INVALID: %w", err)
	}
	if got, err := identity.Tree(filepath.Join(submissionDir, submissionContent)); err != nil || got != m.ContentHash {
		return nil, errors.New("SUBMISSION_INVALID: content does not match manifest")
	}
	for _, c := range m.Changes {
		if !localPath(c.Path) {
			return nil, fmt.Errorf("SUBMISSION_INVALID: path %q escapes", c.Path)
		}
	}
	return &m, nil
}

// Apply rebuilds the submitted workspace at targetDir (which must not
// exist) from a clean baseline and verifies the exact result tree.
func Apply(baseDir, submissionDir, targetDir string) (*SubmissionManifest, error) {
	m, err := ReadSubmission(submissionDir)
	if err != nil {
		return nil, err
	}
	if m.Violation != nil {
		return m, fmt.Errorf("SUBMISSION_VIOLATION: %s", m.Violation.Code)
	}
	if got, err := identity.Tree(baseDir); err != nil || got != m.BaseHash {
		return nil, errors.New("SUBMISSION_BASE_MISMATCH: baseline differs from the captured base")
	}
	if _, err := os.Lstat(targetDir); !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("DEST_EXISTS: %s already exists", targetDir)
	}
	if err := applyTo(baseDir, filepath.Join(submissionDir, submissionContent), targetDir, m); err != nil {
		os.RemoveAll(targetDir)
		return nil, err
	}
	if got, err := identity.Tree(targetDir); err != nil || got != m.ResultHash {
		os.RemoveAll(targetDir)
		return nil, errors.New("SUBMISSION_REPLAY_MISMATCH: applied tree differs from the captured result")
	}
	return m, nil
}

// applyTo copies the baseline to target and replays the changes.
func applyTo(baseDir, content, target string, m *SubmissionManifest) error {
	if err := replicate(baseDir, target); err != nil {
		return err
	}
	if m.Spec.Kind != "patch" {
		for _, scope := range m.Spec.Paths {
			if err := os.RemoveAll(filepath.Join(target, scope)); err != nil {
				return err
			}
		}
	}
	for _, c := range m.Changes {
		dst := filepath.Join(target, c.Path)
		if c.Op == "delete" {
			if err := os.RemoveAll(dst); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		var err error
		switch c.Type {
		case "dir":
			err = os.MkdirAll(dst, 0o755)
		case "symlink":
			os.RemoveAll(dst)
			err = os.Symlink(c.Target, dst)
		case "file":
			os.RemoveAll(dst)
			err = copyFile(filepath.Join(content, c.Path), dst)
			if err == nil {
				mode := os.FileMode(0o644)
				if c.Executable {
					mode = 0o755
				}
				err = os.Chmod(dst, mode)
			}
		default:
			err = fmt.Errorf("SUBMISSION_INVALID: unknown entry type %q", c.Type)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// replicate copies a workspace including symlinks (verbatim) into a new,
// writable directory.
func replicate(src, dst string) error {
	if err := os.Mkdir(dst, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil || rel == "." {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.Mkdir(target, 0o755)
		case d.Type().IsRegular():
			return copyFile(path, target)
		case d.Type()&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		default:
			return fmt.Errorf("COPY_REFUSED: unsupported entry %s", path)
		}
	})
}
