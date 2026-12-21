package experiment

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"harness-builder/internal/identity"
	"harness-builder/internal/knowledge"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
)

var studyTransferSnapshotFolders = map[string]string{
	"experience": "experience",
	"researcher": "initial-researcher",
}

type studyTransferKeep struct {
	name, path string
}

func studyTransferExpand(value string) (string, error) {
	if value == "" {
		return "", errors.New("expected a snapshot directory")
	}
	if value == "~" || strings.HasPrefix(value, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if value == "~" {
			value = home
		} else {
			value = filepath.Join(home, value[2:])
		}
	}
	return value, nil
}

// Resolve an existing prefix like pathlib.Path.resolve(strict=False): missing
// tails stay lexical while existing symlinks are followed.
func studyTransferResolve(value string) (string, error) {
	expanded, err := studyTransferExpand(value)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return "", err
	}
	clean := filepath.Clean(abs)
	cur, suffix := clean, []string{}
	for {
		if _, err := os.Lstat(cur); err == nil {
			real, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", err
			}
			for i := len(suffix) - 1; i >= 0; i-- {
				real = filepath.Join(real, suffix[i])
			}
			return filepath.Clean(real), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean, nil
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

func studyTransferOverlap(a, b string) bool {
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		rel, err := filepath.Rel(pair[0], pair[1])
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

func studyTransferKeepPaths(p *plan.Plan, root string) ([]studyTransferKeep, error) {
	var rows []studyTransferKeep
	add := func(name, value string) error {
		if value == "" {
			return nil
		}
		path, err := studyTransferResolve(value)
		if err != nil {
			return err
		}
		rows = append(rows, studyTransferKeep{name, path})
		return nil
	}
	if err := add("study state", root); err != nil {
		return nil, err
	}
	if p == nil || p.Project == nil || p.Project.Root == "" {
		return rows, nil
	}
	project := p.Project
	relative := func(value string) string {
		if value == "" || filepath.IsAbs(value) {
			return value
		}
		return filepath.Join(project.Root, value)
	}
	for _, item := range []struct{ name, path string }{
		{"project private files", filepath.Join(project.Root, "private")},
		{"project state", filepath.Join(project.Root, "state")},
		{"project scenario", filepath.Join(project.Root, "scenario")},
		{"project qualification", filepath.Join(project.Root, "task-check")},
		{"project exposures", filepath.Join(project.Root, ".hb")},
		{"project output", filepath.Join(project.Root, "output")},
		{"project configuration", filepath.Join(project.Root, "project.toml")},
		{"project site", filepath.Join(project.Root, "site.toml")},
	} {
		if err := add(item.name, item.path); err != nil {
			return nil, err
		}
	}
	paths := []struct{ name, path string }{
		{"task inputs", relative(project.Tasks.Path)},
		{"task labels", relative(project.Tasks.Labels)},
		{"grading rule", relative(project.Evaluation.Rule)},
		{"wrong sample", relative(project.Evaluation.Wrong)},
	}
	if project.Tasks.Table != nil {
		paths = append(paths, struct{ name, path string }{"reserved task table", relative(project.Tasks.Table.Reserved)})
	}
	for _, raw := range project.Evaluation.Checks {
		check, ok := raw.(Object)
		if !ok {
			continue
		}
		for _, field := range []string{"reference", "wrong"} {
			if value, ok := check[field].(string); ok {
				paths = append(paths, struct{ name, path string }{field + " sample", relative(value)})
			}
		}
	}
	if project.Agent.Runtime != "" && !strings.HasPrefix(project.Agent.Runtime, "@") {
		paths = append(paths, struct{ name, path string }{"solver runtime", relative(project.Agent.Runtime)})
	}
	for _, value := range project.Agent.Editable {
		if !strings.HasPrefix(value, "@") {
			paths = append(paths, struct{ name, path string }{"solver input", relative(value)})
		}
	}
	for _, value := range project.Agent.Files {
		paths = append(paths, struct{ name, path string }{"solver input", relative(value)})
	}
	for _, item := range paths {
		if err := add(item.name, item.path); err != nil {
			return nil, err
		}
	}
	for _, name := range project.Materials.Paths {
		if name == "" {
			continue
		}
		if err := add("shared material", project.MaterialPath(name)); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

func studyTransferCheckDisjoint(p *plan.Plan, root, key, source string) error {
	keep, err := studyTransferKeepPaths(p, root)
	if err != nil {
		return err
	}
	path, err := studyTransferResolve(source)
	if err != nil {
		return err
	}
	for _, other := range keep {
		// Versioned snapshots inside this project's experiments are verified
		// against their own ledger below. Other internal files stay private.
		if other.name == "project exposures" && filepath.Base(filepath.Dir(path)) == "versions" {
			repo := filepath.Base(filepath.Dir(filepath.Dir(path)))
			if key == "experience" && repo == "knowledge" || key == "researcher" && repo == "researcher" {
				continue
			}
		}
		if !studyTransferOverlap(path, other.path) {
			continue
		}
		how := "overlaps"
		if path == other.path {
			how = "is"
		} else if strings.HasPrefix(path, other.path+string(os.PathSeparator)) {
			how = "lies inside"
		} else if strings.HasPrefix(other.path, path+string(os.PathSeparator)) {
			how = "contains"
		}
		return fmt.Errorf("--%s: %s %s %s %s; materials are given to the developer agent, so keep them apart from the tasks, the scenario and the state",
			key, path, how, other.name, other.path)
	}
	return nil
}

// studyTransfer mirrors study.py _transfer_input for experience and researcher
// transfers. Compare-tool planning remains in the orchestration layer.
func studyTransfer(p *plan.Plan, root, experience, researcher string, prior Object) (Object, error) {
	if experience != "" && researcher != "" {
		return nil, errors.New("Use only one of --experience or --researcher")
	}
	if experience == "" && researcher == "" {
		result := Object{}
		for _, key := range []string{"experience", "researcher"} {
			if value, ok := prior[key]; ok {
				result[key] = value
			}
		}
		return wire(result)
	}
	key, source := "experience", experience
	if researcher != "" {
		key, source = "researcher", researcher
	}
	if err := studyTransferCheckDisjoint(p, root, key, source); err != nil {
		return nil, err
	}
	var info Object
	var err error
	if key == "researcher" {
		info, err = studyTransferResearcher(source)
	} else {
		info, err = studyTransferExperience(source)
	}
	if err != nil {
		return nil, err
	}
	if err := studyTransferUniqueDigest(p, info); err != nil {
		return nil, err
	}
	return wire(Object{key: info})
}

func studyTransferExperience(source string) (Object, error) {
	expanded, err := studyTransferExpand(source)
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return nil, err
	}
	clean := filepath.Clean(abs)
	info, err := os.Lstat(clean)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("Experience cannot be a link")
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return nil, err
	}
	resolved = filepath.Clean(resolved)
	versions := filepath.Dir(resolved)
	if filepath.Base(versions) == "versions" && filepath.Base(filepath.Dir(versions)) == "knowledge" {
		state := filepath.Dir(filepath.Dir(versions))
		detail, err := knowledge.Inspect(state, filepath.Base(resolved))
		if err != nil {
			return nil, err
		}
		hash, okHash := detail["hash"].(string)
		version, okVersion := detail["version"].(string)
		record, okRecord := detail["record"].(string)
		if !okHash || !okVersion || !okRecord || hash == "" || version == "" || record == "" {
			return nil, errors.New("invalid recorded experience snapshot")
		}
		return Object{"name": "experience", "hash": hash, "version": version, "record": record}, nil
	}
	if _, err := knowledge.Inventory(resolved); err != nil {
		return nil, err
	}
	hash, err := identity.Tree(resolved)
	if err != nil {
		return nil, err
	}
	return Object{"hash": hash, "name": "experience"}, nil
}

func studyTransferResearcher(source string) (Object, error) {
	expanded, err := studyTransferExpand(source)
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return nil, err
	}
	path := filepath.Clean(abs)
	version := filepath.Base(path)
	invalid := errors.New("Use a reviewed researcher/versions/rN snapshot other than r0")
	if filepath.Base(filepath.Dir(path)) != "versions" ||
		filepath.Base(filepath.Dir(filepath.Dir(path))) != "researcher" || version == "r0" {
		return nil, invalid
	}
	if real, err := filepath.EvalSymlinks(path); err != nil || real != path {
		return nil, invalid
	}
	state := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	var meta Object
	var record string
	if _, err := ledger.Read(filepath.Join(state, "ledger"), func(entry ledger.Record) error {
		if entry.Kind != "researcher_saved" {
			return nil
		}
		decoded, err := identity.Decode(entry.Data)
		if err != nil {
			return errors.New("invalid researcher record")
		}
		data, ok := decoded.(Object)
		if !ok || data == nil {
			return errors.New("invalid researcher record")
		}
		if meta == nil && data["version"] == version {
			meta, record = data, entry.Hash
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, fmt.Errorf("No recorded snapshot '%s'", version)
	}
	if _, err := verifyResearcher(state, meta); err != nil {
		return nil, err
	}
	files, err := knowledge.Inventory(path)
	if err != nil {
		return nil, err
	}
	if len(files) != 1 || files[0]["path"] != "GUIDE.md" || files[0]["executable"] != false {
		return nil, errors.New("Local researcher studies accept only a non-executable GUIDE.md")
	}
	if _, err := os.Lstat(filepath.Join(path, "start")); err == nil {
		return nil, errors.New("Local researcher studies accept only a non-executable GUIDE.md")
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	metaVersion, _ := meta["version"].(string)
	metaHash, _ := meta["hash"].(string)
	if metaVersion == "" || metaHash == "" || record == "" || metaVersion != version {
		return nil, errors.New("invalid researcher snapshot record")
	}
	return wire(Object{"version": metaVersion, "record": record, "hash": metaHash, "files": files})
}

func studyTransferUniqueDigest(p *plan.Plan, info Object) error {
	digest, _ := info["hash"].(string)
	if digest == "" {
		return errors.New("invalid transfer digest")
	}
	if p == nil {
		return nil
	}
	if harness, _ := p.Inputs["harness"].(string); harness != "" && harness == digest {
		return errors.New("Transfer input duplicates the initial solver or a shared material")
	}
	duplicate := func(items []any) bool {
		for _, raw := range items {
			item, ok := raw.(Object)
			if ok && item["hash"] == digest {
				return true
			}
		}
		return false
	}
	switch items := p.Inputs["material_files"].(type) {
	case []any:
		if duplicate(items) {
			return errors.New("Transfer input duplicates the initial solver or a shared material")
		}
	case []Object:
		for _, item := range items {
			if item["hash"] == digest {
				return errors.New("Transfer input duplicates the initial solver or a shared material")
			}
		}
	}
	switch items := p.Inputs["materials"].(type) {
	case []any:
		for _, item := range items {
			if item == digest {
				return errors.New("Transfer input duplicates the initial solver or a shared material")
			}
		}
	case []string:
		for _, item := range items {
			if item == digest {
				return errors.New("Transfer input duplicates the initial solver or a shared material")
			}
		}
	}
	return nil
}

func studyTransferRegistered(reg Object) (string, Object, error) {
	var key string
	var info Object
	for _, candidate := range []string{"experience", "researcher"} {
		value, ok := reg[candidate]
		if !ok {
			continue
		}
		if key != "" {
			return "", nil, errors.New("unexpected multiple study transfer inputs")
		}
		object, ok := value.(Object)
		if !ok || object == nil {
			return "", nil, fmt.Errorf("invalid %s snapshot registration", candidate)
		}
		key, info = candidate, object
	}
	if key == "" {
		return "", nil, nil
	}
	if hash, ok := info["hash"].(string); !ok || hash == "" {
		return "", nil, fmt.Errorf("invalid %s snapshot registration", key)
	}
	return key, info, nil
}

func studyTransferVerifySnapshot(folder, key string, expected Object) error {
	hash, ok := expected["hash"].(string)
	if !ok || hash == "" {
		return fmt.Errorf("invalid %s snapshot registration", key)
	}
	if _, err := knowledge.Inventory(folder); err != nil {
		return err
	}
	var got string
	if key == "researcher" {
		var err error
		got, _, err = researcherTree(folder)
		if err != nil {
			return err
		}
	} else {
		var err error
		got, err = identity.Tree(folder)
		if err != nil {
			return err
		}
	}
	if got != hash {
		return fmt.Errorf("Frozen %s changed", key)
	}
	return nil
}

func studyTransferCopy(source, dest string) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("expected a real snapshot directory")
	}
	return filepath.WalkDir(source, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		if entry.IsDir() {
			return os.Mkdir(target, 0700)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errors.New("snapshot must contain only ordinary files without links")
		}
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 {
			return errors.New("snapshot must contain only ordinary files without links")
		}
		in, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		current, err := in.Stat()
		if err != nil || !os.SameFile(info, current) || !current.Mode().IsRegular() {
			in.Close()
			return errors.New("snapshot changed while copying")
		}
		mode := os.FileMode(0600)
		if info.Mode()&0111 != 0 {
			mode = 0700
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			in.Close()
			return err
		}
		_, copyErr := io.Copy(out, in)
		closeOut := out.Close()
		closeIn := in.Close()
		if copyErr != nil || closeOut != nil || closeIn != nil {
			return errors.Join(copyErr, closeOut, closeIn)
		}
		return os.Chmod(target, info.Mode().Perm())
	})
}

// freezeTransfer publishes one immutable transfer snapshot under a fresh
// staging directory. It never replaces an existing snapshot.
func freezeTransfer(root, experience, researcher string, reg Object) error {
	key, info, err := studyTransferRegistered(reg)
	if err != nil || key == "" {
		return err
	}
	source := experience
	if key == "researcher" {
		source = researcher
	}
	if source == "" {
		return fmt.Errorf("Missing frozen %s snapshot", key)
	}
	if root == "" {
		return errors.New("Missing study state directory")
	}
	dest := filepath.Join(root, studyTransferSnapshotFolders[key])
	if _, err := os.Lstat(dest); err == nil {
		return fmt.Errorf("Unregistered %s snapshot", key)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	expanded, err := studyTransferExpand(source)
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return err
	}
	abs = filepath.Clean(abs)
	if err := studyTransferVerifySnapshot(abs, key, info); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(root, ".transfer-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	stage := filepath.Join(tmp, key)
	if err := studyTransferCopy(abs, stage); err != nil {
		return err
	}
	if err := studyTransferVerifySnapshot(stage, key, info); err != nil {
		return err
	}
	if _, err := os.Lstat(dest); err == nil {
		return fmt.Errorf("Unregistered %s snapshot", key)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Chmod(stage, 0700); err != nil {
		return err
	}
	if err := os.Rename(stage, dest); err != nil {
		return err
	}
	return seal(dest)
}

// verifyTransfer rechecks a frozen copy against its registered transfer hash.
func verifyTransfer(root string, reg Object) error {
	key, info, err := studyTransferRegistered(reg)
	if err != nil || key == "" {
		return err
	}
	folder := filepath.Join(root, studyTransferSnapshotFolders[key])
	return studyTransferVerifySnapshot(folder, key, info)
}
