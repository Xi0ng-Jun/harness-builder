package experiment

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"harness-builder/internal/benchmark"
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
	if p.IsBenchmark() {
		if project.Pack != nil && project.Pack.Root != "" {
			if err := add("benchmark pack", project.Pack.Root); err != nil {
				return nil, err
			}
		}
		if project.Benchmark != nil {
			if project.Benchmark.Adapter != "" {
				if err := add("benchmark adapter", relative(project.Benchmark.Adapter)); err != nil {
					return nil, err
				}
			}
			if project.Benchmark.Protocol != "" {
				if err := add("benchmark protocol", relative(project.Benchmark.Protocol)); err != nil {
					return nil, err
				}
			}
			for id, bp := range project.Benchmark.Products {
				if bp.Config != "" {
					if err := add("benchmark product config "+id, relative(bp.Config)); err != nil {
						return nil, err
					}
				}
			}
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
	if p != nil && p.IsBenchmark() && key == "experience" {
		if err := enrichBenchmarkExperienceTransfer(p, source, info); err != nil {
			return nil, err
		}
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
		return fmt.Errorf("PLAN_CHANGED: Frozen %s changed", key)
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

type benchExpFile struct {
	rel    string
	digest string
	text   string
	isText bool
}

func enrichBenchmarkExperienceTransfer(p *plan.Plan, source string, info Object) error {
	resolved, err := studyTransferResolve(source)
	if err != nil {
		return err
	}
	var expFiles []benchExpFile
	var hasOpaqueBinary bool
	err = filepath.WalkDir(resolved, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		rel, rErr := filepath.Rel(resolved, path)
		if rErr != nil {
			return rErr
		}
		dig, fErr := identity.File(path)
		if fErr != nil {
			return fErr
		}
		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			return rErr
		}
		isTxt := utf8.Valid(raw) && !strings.ContainsRune(string(raw), 0)
		if !isTxt {
			hasOpaqueBinary = true
		}
		expFiles = append(expFiles, benchExpFile{rel: filepath.ToSlash(rel), digest: dig, text: string(raw), isText: isTxt})
		return nil
	})
	if err != nil {
		return err
	}

	var srcPack *benchmark.Pack
	srcProject, srcDataset, srcRevision, srcPackID, srcPubPackID := "", "", "", "", ""
	reviewStatus, reviewer := "", ""
	sourcePackHint := ""

	// 1. If experience comes from a recorded experiment snapshot (.../knowledge/versions/eN), inspect its frozen pack.
	versions := filepath.Dir(resolved)
	if filepath.Base(versions) == "versions" && filepath.Base(filepath.Dir(versions)) == "knowledge" {
		srcState := filepath.Dir(filepath.Dir(versions))
		frozenPackDir := filepath.Join(srcState, "frozen", "pack")
		if pk, lErr := benchmark.LoadPack(frozenPackDir); lErr == nil {
			srcPack = pk
			srcDataset = pk.Lock.DatasetID
			srcRevision = pk.Lock.Revision
			srcPackID = pk.Lock.PackID
			srcPubPackID = pk.Lock.PublicPackID
		}
		if rawEv, rErr := os.ReadFile(filepath.Join(srcState, "frozen", "scenario", "scenario.json")); rErr == nil {
			var sc map[string]any
			if json.Unmarshal(rawEv, &sc) == nil {
				if pid, ok := sc["pack_id"].(string); ok && srcPackID == "" {
					srcPackID = pid
				}
				if ppid, ok := sc["public_pack_id"].(string); ok && srcPubPackID == "" {
					srcPubPackID = ppid
				}
			}
		}
	}

	// 2. Check optional manifest.json (from ExportExperience) and review.json inside the snapshot.
	if rawMan, rErr := os.ReadFile(filepath.Join(resolved, "manifest.json")); rErr == nil {
		var man map[string]any
		if json.Unmarshal(rawMan, &man) == nil {
			if v, ok := man["project"].(string); ok && v != "" {
				srcProject = v
			}
			if v, ok := man["review_status"].(string); ok && v != "" {
				reviewStatus = v
			}
			if v, ok := man["source_pack_path"].(string); ok && v != "" {
				sourcePackHint = v
			}
		}
	}
	if rawRecs, rErr := os.ReadFile(filepath.Join(resolved, "records.jsonl")); rErr == nil && srcProject == "" {
		firstLine, _, _ := strings.Cut(strings.TrimSpace(string(rawRecs)), "\n")
		var rec map[string]any
		if firstLine != "" && json.Unmarshal([]byte(firstLine), &rec) == nil {
			if v, ok := rec["project"].(string); ok && v != "" {
				srcProject = v
			}
		}
	}
	if rawRev, rErr := os.ReadFile(filepath.Join(resolved, "review.json")); rErr == nil {
		var rev map[string]any
		if json.Unmarshal(rawRev, &rev) != nil {
			return errors.New("TRANSFER_INVALID: malformed review.json in experience directory")
		}
		if v, ok := rev["review_status"].(string); ok && v != "" {
			reviewStatus = v
		} else if b, ok := rev["reviewed"].(bool); ok && b {
			reviewStatus = "approved"
		}
		if v, ok := rev["reviewer"].(string); ok && v != "" {
			reviewer = v
		}
		if v, ok := rev["source_project"].(string); ok && v != "" {
			srcProject = v
		}
		if v, ok := rev["source_dataset_id"].(string); ok && v != "" && srcDataset == "" {
			srcDataset = v
		}
		if v, ok := rev["source_pack_id"].(string); ok && v != "" {
			if srcPackID != "" && srcPackID != v {
				return errors.New("TRANSFER_INVALID: review.json source_pack_id disagrees with recorded source pack")
			}
			srcPackID = v
		}
		if v, ok := rev["source_public_pack_id"].(string); ok && v != "" && srcPubPackID == "" {
			srcPubPackID = v
		}
		if v, ok := rev["source_pack_path"].(string); ok && v != "" {
			sourcePackHint = v
		}
	}
	if srcPack == nil && sourcePackHint != "" {
		hintPath := sourcePackHint
		if !filepath.IsAbs(hintPath) {
			hintPath = filepath.Join(resolved, hintPath)
		}
		if pk, lErr := benchmark.LoadPack(hintPath); lErr == nil {
			if srcPackID != "" && pk.Lock.PackID != srcPackID {
				return errors.New("TRANSFER_INVALID: source_pack_path pack_id disagrees with declared source_pack_id")
			}
			srcPack = pk
			if srcDataset == "" {
				srcDataset = pk.Lock.DatasetID
			}
			if srcRevision == "" {
				srcRevision = pk.Lock.Revision
			}
			srcPackID = pk.Lock.PackID
			srcPubPackID = pk.Lock.PublicPackID
		}
	}
	if reviewStatus == "" {
		reviewStatus = "manual_review_required"
	}

	if err := checkBenchmarkTransferOverlap(expFiles, srcPack, p.Project.Pack); err != nil {
		return err
	}

	var unverified []string
	if srcPack == nil || (srcPack.Lock.Scope == benchmark.ScopePublic && srcPack.Lock.Reserved.Count > 0) {
		unverified = append(unverified, "source_answers_unavailable")
	}
	tgtPack := p.Project.Pack
	tgtPrivateChecked := true
	if tgtPack.Lock.Scope == benchmark.ScopePublic && tgtPack.Lock.Reserved.Count > 0 {
		tgtPrivateChecked = false
		unverified = append(unverified, "target_reserved_tasks_remote")
	}
	if hasOpaqueBinary {
		unverified = append(unverified, "opaque_binary_experience_file")
	}
	manualRequired := len(unverified) > 0 || (reviewStatus != "approved" && reviewStatus != "reviewed")
	overlapStatus := "checked"
	if manualRequired {
		overlapStatus = "manual_review_required"
	}
	if unverified == nil {
		unverified = []string{}
	}

	info["source"] = Object{
		"project":        emptyToNilTransfer(srcProject),
		"dataset_id":     emptyToNilTransfer(srcDataset),
		"revision":       emptyToNilTransfer(srcRevision),
		"pack_id":        emptyToNilTransfer(srcPackID),
		"public_pack_id": emptyToNilTransfer(srcPubPackID),
	}
	info["review_status"] = reviewStatus
	if reviewer != "" {
		info["reviewer"] = reviewer
	}
	info["overlap_check"] = Object{
		"status":                 overlapStatus,
		"manual_review_required": manualRequired,
		"zero_leak_proven":       false,
		"source_checked":         srcPack != nil,
		"target_private_checked": tgtPrivateChecked,
		"unverified_reasons":     unverified,
	}
	return nil
}

func emptyToNilTransfer(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func collectPackPublicBaselineLines(pk *benchmark.Pack, onlyPractice bool) (map[string]bool, map[string]bool) {
	digests := map[string]bool{}
	lines := map[string]bool{}
	if pk == nil {
		return digests, lines
	}
	addTree := func(root string) {
		if root == "" {
			return
		}
		_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if dig, fErr := identity.File(path); fErr == nil {
				digests[dig] = true
			}
			if raw, rErr := os.ReadFile(path); rErr == nil && utf8.Valid(raw) {
				for _, ln := range strings.Split(string(raw), "\n") {
					trimmed := strings.TrimSpace(ln)
					if len(trimmed) >= 6 {
						lines[trimmed] = true
					}
				}
			}
			return nil
		})
	}
	for _, t := range pk.Tasks() {
		if onlyPractice && t.Split != benchmark.SplitPractice {
			continue
		}
		if tp, err := pk.TaskPaths(t.ID); err == nil {
			addTree(tp.Instruction)
			addTree(tp.Workspace)
		}
	}
	return digests, lines
}

func collectProtectedTransferArtifacts(pk *benchmark.Pack, role string, checkReservedPublic bool) (map[string]string, map[string]string) {
	protectedDigests := map[string]string{}
	protectedLines := map[string]string{}
	if pk == nil {
		return protectedDigests, protectedLines
	}
	pubDigests, pubLines := collectPackPublicBaselineLines(pk, checkReservedPublic)
	scanPath := func(root, label string) {
		if root == "" {
			return
		}
		_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if dig, fErr := identity.File(path); fErr == nil && !pubDigests[dig] {
				protectedDigests[dig] = label
			}
			if raw, rErr := os.ReadFile(path); rErr == nil && utf8.Valid(raw) {
				for _, ln := range strings.Split(string(raw), "\n") {
					trimmed := strings.TrimSpace(ln)
					if len(trimmed) >= 6 && !pubLines[trimmed] {
						protectedLines[trimmed] = label
					}
				}
			}
			return nil
		})
	}
	for _, t := range pk.Tasks() {
		tp, err := pk.TaskPaths(t.ID)
		if err != nil {
			continue
		}
		scanPath(tp.Private, fmt.Sprintf("%s private grading/answers (%s)", role, t.ID))
		scanPath(tp.Reference, fmt.Sprintf("%s reference answer (%s)", role, t.ID))
		if checkReservedPublic && t.Split == benchmark.SplitReserved {
			scanPath(tp.Instruction, fmt.Sprintf("%s reserved task prompt (%s)", role, t.ID))
			scanPath(tp.Workspace, fmt.Sprintf("%s reserved task workspace (%s)", role, t.ID))
		}
	}
	return protectedDigests, protectedLines
}

func collectJSONStrings(v any, out *strings.Builder) {
	switch x := v.(type) {
	case string:
		out.WriteString(x)
		out.WriteByte('\n')
	case []any:
		for _, item := range x {
			collectJSONStrings(item, out)
		}
	case map[string]any:
		for k, val := range x {
			out.WriteString(k)
			out.WriteByte('\n')
			collectJSONStrings(val, out)
		}
	}
}

func expandedTransferScanText(rel, text string) string {
	lower := strings.ToLower(rel)
	if !strings.HasSuffix(lower, ".json") && !strings.HasSuffix(lower, ".jsonl") {
		return text
	}
	var extra strings.Builder
	extra.WriteString(text)
	extra.WriteByte('\n')
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		var v any
		if json.Unmarshal([]byte(trimmed), &v) == nil {
			collectJSONStrings(v, &extra)
		}
	}
	var whole any
	if json.Unmarshal([]byte(text), &whole) == nil {
		collectJSONStrings(whole, &extra)
	}
	return extra.String()
}

func checkBenchmarkTransferOverlap(expFiles []benchExpFile, srcPack, tgtPack *benchmark.Pack) error {
	srcDigs, srcLines := collectProtectedTransferArtifacts(srcPack, "source pack", false)
	tgtDigs, tgtLines := collectProtectedTransferArtifacts(tgtPack, "target pack", true)

	for _, ef := range expFiles {
		if lbl, ok := srcDigs[ef.digest]; ok {
			return fmt.Errorf("TRANSFER_OVERLAP: experience file %s matches %s", ef.rel, lbl)
		}
		if lbl, ok := tgtDigs[ef.digest]; ok {
			return fmt.Errorf("TRANSFER_OVERLAP: experience file %s matches %s", ef.rel, lbl)
		}
		if !ef.isText {
			continue
		}
		scanText := expandedTransferScanText(ef.rel, ef.text)
		for token, lbl := range srcLines {
			if strings.Contains(scanText, token) {
				return fmt.Errorf("TRANSFER_OVERLAP: experience file %s overlaps %s", ef.rel, lbl)
			}
		}
		for token, lbl := range tgtLines {
			if strings.Contains(scanText, token) {
				return fmt.Errorf("TRANSFER_OVERLAP: experience file %s overlaps %s", ef.rel, lbl)
			}
		}
	}
	return nil
}
