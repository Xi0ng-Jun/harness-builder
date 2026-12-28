package benchmark

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"time"
	"unsafe"

	"harness-builder/internal/identity"
)

// LockFile pins a sealed pack's identity at its root.
const LockFile = "pack.lock.json"

// Pack scopes: the data owner's full pack, its public export, and a
// read-only derivation released for historical replay.
const (
	ScopeLocal  = "local"
	ScopePublic = "public"
	ScopeReplay = "replay"
)

// Lock is pack.lock.json. pack_id digests every other field; public_pack_id
// digests only the public view, identical for a full pack and its export.
type Lock struct {
	Schema                int                 `json:"schema"`
	PackID                string              `json:"pack_id"`
	PublicPackID          string              `json:"public_pack_id"`
	Scope                 string              `json:"scope"`
	Blind                 bool                `json:"blind"`
	PreviouslyUsed        bool                `json:"previously_used"`
	DatasetID             string              `json:"dataset_id"`
	Revision              string              `json:"revision"`
	AdapterDigest         string              `json:"adapter_digest"`
	CatalogDigest         string              `json:"catalog_digest"`
	DataDigest            string              `json:"data_digest"`
	RequireDisjointGroups bool                `json:"require_disjoint_groups"`
	Tasks                 []LockTask          `json:"tasks"`
	Split                 map[string][]string `json:"split"`
	Groups                map[string][]string `json:"groups"`
	Environments          map[string]string   `json:"environments"`
	GroupOverlap          []string            `json:"group_overlap"`
	Reserved              ReservedCommitment  `json:"reserved"`
	Provenance            []Provenance        `json:"provenance"`
}

// LockTask holds content digests for one task; directories use identity.Tree.
type LockTask struct {
	ID          string            `json:"id"`
	Split       string            `json:"split"`
	Group       string            `json:"group"`
	SourceID    string            `json:"source_id,omitempty"`
	Environment string            `json:"environment"`
	Instruction string            `json:"instruction"`
	Workspace   string            `json:"workspace"`
	Private     string            `json:"private"`
	Checks      map[string]string `json:"checks,omitempty"`
}

// ReservedCommitment publishes the reserved task count and an opaque keyed
// commitment. The key derives from reserved private content, so the value
// cannot be reversed into IDs or answers by a holder of the public pack.
type ReservedCommitment struct {
	Count      int    `json:"count"`
	Commitment string `json:"commitment"`
}

// Provenance links a derived pack to its source pack.
type Provenance struct {
	PackID       string   `json:"pack_id"`
	PublicPackID string   `json:"public_pack_id"`
	Scope        string   `json:"scope"`
	Purpose      string   `json:"purpose,omitempty"`
	Tasks        []string `json:"tasks,omitempty"`
}

// Pack is an immutable, verified pack directory.
type Pack struct {
	Root     string
	Lock     Lock
	Manifest *Manifest
	Catalog  *Catalog
	tasks    map[string]*Task
	digests  map[string]*LockTask
}

// TaskPaths are absolute paths of a task's sealed inputs.
type TaskPaths struct {
	Instruction, Workspace, Private string
	Reference, Wrong                string // empty when not declared
}

// Runner executes adapter operations. NativeRunner calls the process
// directly; a sandboxing Runner may be injected by the caller.
type Runner interface {
	Call(ctx context.Context, m *Manifest, op string, req map[string]any, opts CallOptions) (*CallResult, error)
}

// NativeRunner runs adapter commands as host processes.
type NativeRunner struct{}

func (NativeRunner) Call(ctx context.Context, m *Manifest, op string, req map[string]any, opts CallOptions) (*CallResult, error) {
	return m.CallCommand(ctx, op, req, opts)
}

// PrepareOptions controls Prepare. A declared prepare command only runs
// when AllowDynamic is set or a Runner is injected.
type PrepareOptions struct {
	AllowDynamic          bool
	Runner                Runner
	Timeout               time.Duration
	RequireDisjointGroups bool
}

// AdapterDir and DataDir locate the sealed copies inside a pack.
func (p *Pack) AdapterDir() string { return filepath.Join(p.Root, "adapter") }
func (p *Pack) DataDir() string    { return filepath.Join(p.Root, "data") }

// Task returns a catalog entry available in this pack's scope.
func (p *Pack) Task(id string) (*Task, bool) {
	t, ok := p.tasks[id]
	return t, ok
}

// Tasks returns the catalog tasks in locked order.
func (p *Pack) Tasks() []Task { return slices.Clone(p.Catalog.Tasks) }

// BaselineHash returns the locked identity.Tree of a task's workspace.
func (p *Pack) BaselineHash(id string) (string, error) {
	d, ok := p.digests[id]
	if !ok {
		return "", fmt.Errorf("TASK_UNKNOWN: %s", id)
	}
	return d.Workspace, nil
}

// TaskPaths resolves a task's sealed files.
func (p *Pack) TaskPaths(id string) (TaskPaths, error) {
	t, ok := p.tasks[id]
	if !ok {
		return TaskPaths{}, fmt.Errorf("TASK_UNKNOWN: %s", id)
	}
	data := p.DataDir()
	tp := TaskPaths{Instruction: filepath.Join(data, t.Public.Instruction), Workspace: filepath.Join(data, t.Public.Workspace),
		Private: filepath.Join(data, t.Private)}
	if t.Checks != nil && t.Checks.Reference != "" {
		tp.Reference = filepath.Join(data, t.Checks.Reference)
	}
	if t.Checks != nil && t.Checks.Wrong != "" {
		tp.Wrong = filepath.Join(data, t.Checks.Wrong)
	}
	return tp, nil
}

// toValue converts a Go value into the decoded-JSON form identity hashes.
func toValue(v any) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return identity.Decode(raw)
}

func digestOf(v any) (string, error) {
	val, err := toValue(v)
	if err != nil {
		return "", err
	}
	return identity.Digest(val)
}

// pathDigest hashes a regular file or directory tree.
func pathDigest(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return identity.Tree(path)
	}
	return identity.File(path)
}

func publicView(l *Lock) map[string]any {
	var practice []LockTask
	envs, groups := map[string]string{}, map[string][]string{}
	for _, t := range l.Tasks {
		if t.Split == SplitPractice {
			practice = append(practice, t)
			envs[t.Environment] = l.Environments[t.Environment]
			groups[t.Group] = append(groups[t.Group], t.ID)
		}
	}
	return map[string]any{"schema": 1, "kind": "hb-benchmark-public-pack", "dataset_id": l.DatasetID,
		"revision": l.Revision, "adapter_digest": l.AdapterDigest, "practice": practice, "environments": envs,
		"groups": groups, "require_disjoint_groups": l.RequireDisjointGroups, "reserved": l.Reserved}
}

func reservedCommitment(tasks []LockTask, envs map[string]string) ReservedCommitment {
	var reserved []LockTask
	key := sha256.New()
	key.Write([]byte("hb-benchmark-reserved-key\n"))
	for _, t := range tasks {
		if t.Split == SplitReserved {
			reserved = append(reserved, t)
			fmt.Fprintf(key, "%s\n%s\n", t.Private, t.Workspace)
		}
	}
	if len(reserved) == 0 {
		return ReservedCommitment{}
	}
	used := map[string]string{}
	for _, t := range reserved {
		used[t.Environment] = envs[t.Environment]
	}
	msg, _ := json.Marshal(map[string]any{"tasks": reserved, "environments": used})
	mac := hmac.New(sha256.New, key.Sum(nil))
	mac.Write(msg)
	return ReservedCommitment{Count: len(reserved), Commitment: fmt.Sprintf("%x", mac.Sum(nil))}
}

// buildLock recomputes a lock from the files under root. meta supplies the
// fields that are not derivable from content (scope, provenance, and for a
// public pack the reserved commitment it cannot recompute).
func buildLock(root string, meta Lock) (*Lock, *Catalog, *Manifest, error) {
	m, err := LoadManifest(filepath.Join(root, "adapter"))
	if err != nil {
		return nil, nil, nil, err
	}
	data := filepath.Join(root, "data")
	cat, err := LoadCatalog(data, CatalogOptions{RequireDisjointGroups: meta.RequireDisjointGroups})
	if err != nil {
		return nil, nil, nil, err
	}
	l := meta
	l.Schema, l.PackID, l.PublicPackID = 1, "", ""
	l.DatasetID, l.Revision = cat.DatasetID, cat.Revision
	l.RequireDisjointGroups = meta.RequireDisjointGroups || cat.RequireDisjointGroups
	if l.AdapterDigest, err = identity.Tree(m.Root); err != nil {
		return nil, nil, nil, err
	}
	if l.DataDigest, err = identity.Tree(data); err != nil {
		return nil, nil, nil, err
	}
	rawCat, err := os.ReadFile(filepath.Join(data, CatalogFile))
	if err != nil {
		return nil, nil, nil, err
	}
	decoded, err := identity.Decode(rawCat)
	if err != nil {
		return nil, nil, nil, err
	}
	if l.CatalogDigest, err = identity.Digest(decoded); err != nil {
		return nil, nil, nil, err
	}
	l.Environments = map[string]string{}
	for id, decl := range cat.Environments {
		v, _ := identity.Decode(decl)
		if l.Environments[id], err = identity.Digest(v); err != nil {
			return nil, nil, nil, err
		}
	}
	l.Tasks, l.Split, l.Groups = nil, map[string][]string{SplitPractice: {}, SplitReserved: {}}, map[string][]string{}
	for _, t := range cat.Tasks {
		lt := LockTask{ID: t.ID, Split: t.Split, Group: t.Group, SourceID: t.SourceID, Environment: t.Environment}
		for dst, rel := range map[*string]string{&lt.Instruction: t.Public.Instruction, &lt.Workspace: t.Public.Workspace, &lt.Private: t.Private} {
			if *dst, err = pathDigest(filepath.Join(data, rel)); err != nil {
				return nil, nil, nil, fmt.Errorf("task %s: %w", t.ID, err)
			}
		}
		if t.Checks != nil {
			lt.Checks = map[string]string{}
			for kind, rel := range map[string]string{"reference": t.Checks.Reference, "wrong": t.Checks.Wrong} {
				if rel != "" {
					if lt.Checks[kind], err = identity.Tree(filepath.Join(data, rel)); err != nil {
						return nil, nil, nil, err
					}
				}
			}
			if len(t.Checks.Expected) > 0 {
				if lt.Checks["expected"], err = digestOf(t.Checks.Expected); err != nil {
					return nil, nil, nil, err
				}
			}
		}
		l.Tasks = append(l.Tasks, lt)
		l.Split[t.Split] = append(l.Split[t.Split], t.ID)
		l.Groups[t.Group] = append(l.Groups[t.Group], t.ID)
	}
	l.GroupOverlap = cat.GroupOverlap
	// Without source_id, identical solver-visible content across splits is
	// still the same source and would leak reserved tasks into practice.
	seen := map[string]string{}
	for _, t := range l.Tasks {
		key := t.Instruction + "/" + t.Workspace
		if other, ok := seen[key]; ok && other != t.Split {
			return nil, nil, nil, fmt.Errorf("CATALOG_INVALID: task %s duplicates the public content of a task in another split", t.ID)
		}
		seen[key] = t.Split
	}
	if l.GroupOverlap == nil {
		l.GroupOverlap = []string{}
	}
	if l.Provenance == nil {
		l.Provenance = []Provenance{}
	}
	if l.Scope == ScopePublic {
		if len(l.Split[SplitReserved]) > 0 {
			return nil, nil, nil, errors.New("PACK_INVALID: public pack contains reserved tasks")
		}
	} else {
		l.Reserved = reservedCommitment(l.Tasks, l.Environments)
	}
	if l.PublicPackID, err = digestOf(publicView(&l)); err != nil {
		return nil, nil, nil, err
	}
	if l.PackID, err = digestOf(l); err != nil { // PackID is empty while hashing
		return nil, nil, nil, err
	}
	return &l, cat, m, nil
}

// Prepare seals a new pack at destDir, which must not exist. Static data is
// validated as-is; a declared prepare command runs only when trusted.
func Prepare(ctx context.Context, adapterDir, sourceDir, destDir string, opts PrepareOptions) (*Pack, error) {
	m, err := LoadManifest(adapterDir)
	if err != nil {
		return nil, err
	}
	source, err := realDir(sourceDir)
	if err != nil {
		return nil, fmt.Errorf("PREPARE_SOURCE: %w", err)
	}
	if len(m.Commands.Prepare) > 0 && !opts.AllowDynamic && opts.Runner == nil {
		return nil, errors.New("PREPARE_UNTRUSTED: adapter declares a prepare command; allow dynamic preparation or inject a sandboxed runner")
	}
	return publishPack(destDir, func(tmp string) (Lock, error) {
		if err := copyTree(m.Root, filepath.Join(tmp, "adapter"), nil); err != nil {
			return Lock{}, err
		}
		pm, err := LoadManifest(filepath.Join(tmp, "adapter"))
		if err != nil {
			return Lock{}, err
		}
		data := filepath.Join(tmp, "data")
		if len(pm.Commands.Prepare) == 0 {
			if err := copyTree(source, data, nil); err != nil {
				return Lock{}, err
			}
		} else if err := runPrepare(ctx, pm, source, data, opts); err != nil {
			return Lock{}, err
		}
		return Lock{Scope: ScopeLocal, RequireDisjointGroups: opts.RequireDisjointGroups}, nil
	})
}

func runPrepare(ctx context.Context, m *Manifest, source, data string, opts PrepareOptions) error {
	if err := os.Mkdir(data, 0o755); err != nil {
		return err
	}
	runner := opts.Runner
	if runner == nil {
		runner = NativeRunner{}
	}
	if _, err := runner.Call(ctx, m, "prepare", map[string]any{"source": source, "dest": data}, CallOptions{Timeout: opts.Timeout}); err != nil {
		return err
	}
	// Converter output must be plain files and directories only.
	return checkPlainTree(data)
}

// LoadPack verifies a sealed pack by recomputing its lock from content.
func LoadPack(root string) (*Pack, error) {
	real, err := realDir(root)
	if err != nil {
		return nil, fmt.Errorf("PACK_INVALID: %w", err)
	}
	raw, err := os.ReadFile(filepath.Join(real, LockFile))
	if err != nil {
		return nil, fmt.Errorf("PACK_INVALID: %w", err)
	}
	stored, err := decodeLock(raw)
	if err != nil {
		return nil, err
	}
	if !slices.Contains([]string{ScopeLocal, ScopePublic, ScopeReplay}, stored.Scope) {
		return nil, fmt.Errorf("PACK_INVALID: unknown scope %q", stored.Scope)
	}
	meta := Lock{Scope: stored.Scope, Blind: stored.Blind, PreviouslyUsed: stored.PreviouslyUsed,
		RequireDisjointGroups: stored.RequireDisjointGroups, Provenance: stored.Provenance, Reserved: stored.Reserved}
	l, cat, m, err := buildLock(real, meta)
	if err != nil {
		return nil, fmt.Errorf("PACK_TAMPERED: %w", err)
	}
	want, _ := toValue(l)
	got, _ := toValue(stored)
	wantRaw, _ := identity.Canonical(want)
	gotRaw, _ := identity.Canonical(got)
	if string(wantRaw) != string(gotRaw) {
		return nil, errors.New("PACK_TAMPERED: pack content does not match pack.lock.json")
	}
	p := &Pack{Root: real, Lock: *l, Manifest: m, Catalog: cat, tasks: map[string]*Task{}, digests: map[string]*LockTask{}}
	for i := range cat.Tasks {
		p.tasks[cat.Tasks[i].ID] = &cat.Tasks[i]
		p.digests[l.Tasks[i].ID] = &p.Lock.Tasks[i]
	}
	return p, nil
}

func decodeLock(raw []byte) (*Lock, error) {
	if _, err := identity.Decode(raw); err != nil {
		return nil, fmt.Errorf("PACK_INVALID: %w", err)
	}
	var l Lock
	if err := strictJSON(raw, &l); err != nil {
		return nil, fmt.Errorf("PACK_INVALID: %w", err)
	}
	if l.Schema != 1 {
		return nil, errors.New("PACK_INVALID: lock schema must be 1")
	}
	return &l, nil
}

func strictJSON(raw []byte, v any) error {
	d := json.NewDecoder(bytesReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.More() {
		return errors.New("trailing JSON")
	}
	return nil
}

// publishPack builds a pack in a temporary sibling, seals it read-only and
// renames it into place. destDir must not exist.
func publishPack(destDir string, build func(tmp string) (Lock, error)) (*Pack, error) {
	tmp, commit, abort, err := stageDir(destDir)
	if err != nil {
		return nil, err
	}
	defer abort()
	meta, err := build(tmp)
	if err != nil {
		return nil, err
	}
	l, _, _, err := buildLock(tmp, meta)
	if err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(tmp, LockFile), append(raw, '\n'), 0o644); err != nil {
		return nil, err
	}
	dest, err := commit()
	if err != nil {
		return nil, err
	}
	return LoadPack(dest)
}

// ExportPublic writes the developer-side projection of a pack: adapter,
// practice tasks and practice environments only. Reserved tasks survive
// solely as the count and opaque commitment inside public_pack_id.
func ExportPublic(p *Pack, destDir string) (*Pack, error) {
	var keep []Task
	for _, t := range p.Catalog.Tasks {
		if t.Split == SplitPractice {
			keep = append(keep, t)
		}
	}
	prov := append(slices.Clone(p.Lock.Provenance), Provenance{PackID: p.Lock.PackID, PublicPackID: p.Lock.PublicPackID, Scope: p.Lock.Scope})
	return derivePack(p, destDir, keep, Lock{Scope: ScopePublic, Reserved: p.Lock.Reserved,
		RequireDisjointGroups: p.Lock.RequireDisjointGroups, Provenance: prov})
}

// ReplayOptions selects the tasks released for historical replay.
type ReplayOptions struct {
	Tasks   []string // defaults to every task in the source pack
	Purpose string
}

// DeriveReplayPack writes a read-only replay pack (blind=false,
// previously_used=true) with a provenance chain. The source is untouched.
func DeriveReplayPack(src *Pack, destDir string, opts ReplayOptions) (*Pack, error) {
	ids := opts.Tasks
	if len(ids) == 0 {
		for _, t := range src.Catalog.Tasks {
			ids = append(ids, t.ID)
		}
	}
	var keep []Task
	for _, t := range src.Catalog.Tasks {
		if slices.Contains(ids, t.ID) {
			keep = append(keep, t)
		}
	}
	if len(keep) != len(ids) {
		return nil, errors.New("REPLAY_INVALID: unknown or duplicate task in replay selection")
	}
	prov := append(slices.Clone(src.Lock.Provenance), Provenance{PackID: src.Lock.PackID, PublicPackID: src.Lock.PublicPackID,
		Scope: src.Lock.Scope, Purpose: opts.Purpose, Tasks: slices.Sorted(slices.Values(ids))})
	return derivePack(src, destDir, keep, Lock{Scope: ScopeReplay, Blind: false, PreviouslyUsed: true,
		RequireDisjointGroups: src.Lock.RequireDisjointGroups, Provenance: prov})
}

// derivePack copies the adapter and only the files of the kept tasks,
// refusing when an omitted task's files sit inside a kept path.
func derivePack(src *Pack, destDir string, keep []Task, meta Lock) (*Pack, error) {
	if len(keep) == 0 {
		return nil, errors.New("PACK_INVALID: derived pack would contain no tasks")
	}
	kept := map[string]bool{}
	var keepPaths []string
	for _, t := range keep {
		kept[t.ID] = true
		keepPaths = append(keepPaths, t.paths()...)
	}
	for _, t := range src.Catalog.Tasks {
		if kept[t.ID] {
			continue
		}
		for _, omitted := range t.paths() {
			for _, k := range keepPaths {
				if within(k, omitted) {
					return nil, fmt.Errorf("PACK_DERIVE_OVERLAP: files of omitted task %q lie inside a kept path", t.ID)
				}
			}
		}
	}
	envs := map[string]json.RawMessage{}
	for _, t := range keep {
		envs[t.Environment] = src.Catalog.Environments[t.Environment]
	}
	cat := Catalog{Schema: 1, DatasetID: src.Catalog.DatasetID, Revision: src.Catalog.Revision,
		RequireDisjointGroups: src.Catalog.RequireDisjointGroups, Environments: envs, Tasks: keep}
	return publishPack(destDir, func(tmp string) (Lock, error) {
		if err := copyTree(src.AdapterDir(), filepath.Join(tmp, "adapter"), nil); err != nil {
			return Lock{}, err
		}
		data := filepath.Join(tmp, "data")
		if err := os.Mkdir(data, 0o755); err != nil {
			return Lock{}, err
		}
		seen := map[string]bool{}
		for _, rel := range keepPaths {
			if seen[rel] {
				continue
			}
			seen[rel] = true
			if err := copyEntry(src.DataDir(), data, rel); err != nil {
				return Lock{}, err
			}
		}
		raw, err := json.MarshalIndent(cat, "", "  ")
		if err != nil {
			return Lock{}, err
		}
		return meta, os.WriteFile(filepath.Join(data, CatalogFile), append(raw, '\n'), 0o644)
	})
}

func bytesReader(b []byte) *bytes.Reader { return bytes.NewReader(b) }

// stageDir creates a temporary sibling of dest (which must not exist).
// commit seals the staged tree read-only and renames it into place without
// replacing anything; abort removes an uncommitted stage.
func stageDir(dest string) (tmp string, commit func() (string, error), abort func(), err error) {
	abs, err := filepath.Abs(dest)
	if err != nil {
		return "", nil, nil, err
	}
	if _, err := os.Lstat(abs); !errors.Is(err, os.ErrNotExist) {
		return "", nil, nil, fmt.Errorf("DEST_EXISTS: %s already exists", dest)
	}
	parent, err := realDir(filepath.Dir(abs))
	if err != nil {
		return "", nil, nil, err
	}
	abs = filepath.Join(parent, filepath.Base(abs))
	tmp, err = os.MkdirTemp(parent, "."+filepath.Base(abs)+".tmp-")
	if err != nil {
		return "", nil, nil, err
	}
	done := false
	abort = func() {
		if !done {
			unseal(tmp)
			os.RemoveAll(tmp)
		}
	}
	commit = func() (string, error) {
		if err := seal(tmp); err != nil {
			return "", err
		}
		if err := renameNoReplace(tmp, abs); err != nil {
			return "", fmt.Errorf("DEST_EXISTS: %w", err)
		}
		done = true
		if d, err := os.Open(parent); err == nil {
			d.Sync()
			d.Close()
		}
		return abs, nil
	}
	return tmp, commit, abort, nil
}

func renameNoReplace(from, to string) error {
	fromP, err := syscall.BytePtrFromString(from)
	if err != nil {
		return err
	}
	toP, err := syscall.BytePtrFromString(to)
	if err != nil {
		return err
	}
	atFDCWD, renameNoReplaceFlag := -100, uintptr(1)
	sysno := map[string]uintptr{"amd64": 316, "arm64": 276}[runtime.GOARCH] // renameat2
	errno := syscall.ENOSYS
	if sysno != 0 {
		_, _, errno = syscall.Syscall6(sysno, uintptr(atFDCWD), uintptr(unsafe.Pointer(fromP)),
			uintptr(atFDCWD), uintptr(unsafe.Pointer(toP)), renameNoReplaceFlag, 0)
	}
	if errno == syscall.ENOSYS || errno == syscall.EINVAL {
		if _, err := os.Lstat(to); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s exists", to)
		}
		return os.Rename(from, to)
	}
	if errno != 0 {
		return errno
	}
	return nil
}

// seal removes every write bit, keeping execute bits of executables.
func seal(root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("cannot seal non-regular file %s", path)
		}
		mode := os.FileMode(0o444)
		if info.Mode().Perm()&0o111 != 0 {
			mode = 0o555
		}
		return os.Chmod(path, mode)
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chmod(dirs[i], 0o555); err != nil {
			return err
		}
	}
	return nil
}

func unseal(root string) {
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			os.Chmod(path, 0o755)
		}
		return nil
	})
}

// checkPlainTree refuses links, hardlinks, devices, FIFOs and sockets.
func checkPlainTree(root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return fmt.Errorf("PACK_INVALID: unsupported or hard-linked entry %s", path)
		}
		return nil
	})
}

// copyTree copies plain files and directories, preserving the execute bit
// and refusing anything else. __pycache__ is skipped, as identity.Tree does.
func copyTree(src, dst string, skip func(rel string) bool) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel != "." && (d.Name() == "__pycache__" || skip != nil && skip(rel)) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o755)
		case d.Type().IsRegular():
			return copyFile(path, target)
		default:
			return fmt.Errorf("COPY_REFUSED: unsupported entry %s", path)
		}
	})
}

// copyEntry copies root/rel (file or directory) to dstRoot/rel.
func copyEntry(root, dstRoot, rel string) error {
	src := filepath.Join(root, rel)
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	target := filepath.Join(dstRoot, rel)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	if info.IsDir() {
		return copyTree(src, target, nil)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("COPY_REFUSED: unsupported entry %s", src)
	}
	return copyFile(src, target)
}

func copyFile(src, dst string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("COPY_REFUSED: %s is not a regular file", src)
	}
	mode := os.FileMode(0o644)
	if info.Mode().Perm()&0o111 != 0 {
		mode = 0o755
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, in); err == nil {
		err = out.Chmod(mode)
	}
	return errors.Join(err, out.Close())
}
