package plan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"

	"harness-builder/internal/identity"
	"harness-builder/internal/knowledge"
	"harness-builder/internal/ledger"
	"harness-builder/internal/skills"
)

var (
	assetResearcherVer = regexp.MustCompile(`^r(0|[1-9][0-9]*)$`)
	assetExperienceVer = regexp.MustCompile(`^e[0-9]+$`)
	assetSecretPattern = regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{12,}`)
)

// AssetOptions holds inherited assets requested on optimize/go CLI flags
// (docs/io-contract.md §1.2, §1.3, §7).
type AssetOptions struct {
	Researcher string
	Experience []string
	Skills     []string
	MemoryPack string
}

func (o AssetOptions) Empty() bool {
	return strings.TrimSpace(o.Researcher) == "" && len(o.Experience) == 0 &&
		len(o.Skills) == 0 && strings.TrimSpace(o.MemoryPack) == ""
}

type resolvedAssets struct {
	researcherDir string
	researcherSum string
	experiences   []resolvedExperienceAsset
	skills        []skills.Discovered
	memoryPackSrc string
	memoryPackSum string
}

type resolvedExperienceAsset struct {
	version string
	dir     string
	hash    string
	source  string
}

func (p *Plan) AssetsEmpty() bool {
	return p.assetOpts == nil && p.restoredAssets == nil
}

func (p *Plan) AssetsInput() Object {
	if p == nil || p.Inputs == nil {
		return nil
	}
	obj, _ := p.Inputs["assets"].(Object)
	return obj
}

// RestoreFrozenAssets re-attaches the approved assets object recorded in the
// ledger when resuming an experiment without repeating CLI asset flags.
func (p *Plan) RestoreFrozenAssets(assets Object) error {
	if len(assets) == 0 {
		return nil
	}
	p.restoredAssets = assets
	p.Inputs["assets"] = assets
	p.Summary["assets"] = assets
	digest, err := identity.Digest(p.Inputs)
	if err != nil {
		return err
	}
	p.ID = digest
	p.Summary["plan_id"] = digest
	return nil
}

// BindAssets resolves, validates, and content-hashes inherited assets into
// p.Inputs["assets"] so they participate in plan_id, Freeze, and lock.json.
func (p *Plan) BindAssets(opts AssetOptions) error {
	if opts.Empty() {
		return nil
	}
	if p.Project == nil {
		return errors.New("inherited assets require a project configuration")
	}
	forbidden, err := p.forbiddenAssetPaths()
	if err != nil {
		return err
	}
	checkOverlap := func(label, target string) error {
		abs, err := filepath.Abs(target)
		if err != nil {
			return err
		}
		abs = filepath.Clean(abs)
		for _, bad := range forbidden {
			if assetPathOverlaps(abs, bad.path) {
				return fmt.Errorf("%s overlaps protected %s", label, bad.name)
			}
		}
		return nil
	}

	resolved := &resolvedAssets{}
	assetsObj := Object{
		"experience": []any{},
		"skills":     []any{},
	}

	// 1. Researcher
	if raw := strings.TrimSpace(opts.Researcher); raw != "" {
		resObj, dir, hexSum, err := p.resolveResearcherAsset(raw, checkOverlap)
		if err != nil {
			return err
		}
		resolved.researcherDir = dir
		resolved.researcherSum = hexSum
		assetsObj["researcher"] = resObj
	}

	// 2. Experience
	expRows := []any{}
	seenExp := map[string]bool{}
	for _, raw := range opts.Experience {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		row, item, err := p.resolveExperienceAsset(raw, checkOverlap)
		if err != nil {
			return err
		}
		key := item.version + "@" + item.hash
		if seenExp[key] {
			continue
		}
		seenExp[key] = true
		resolved.experiences = append(resolved.experiences, item)
		expRows = append(expRows, row)
	}
	assetsObj["experience"] = expRows

	// 3. Skills
	skillRows := []any{}
	seenSkills := map[string]bool{}
	for _, raw := range opts.Skills {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		found, err := p.resolveSkillAssets(raw, checkOverlap)
		if err != nil {
			return err
		}
		for _, sk := range found {
			if seenSkills[sk.Name] {
				return fmt.Errorf("duplicate inherited skill %q", sk.Name)
			}
			seenSkills[sk.Name] = true
			resolved.skills = append(resolved.skills, sk)
			entry := Object{
				"name": sk.Name,
				"hash": "sha256:" + sk.Hash,
			}
			if sk.Origin != "" {
				entry["origin"] = sk.Origin
			}
			skillRows = append(skillRows, entry)
		}
	}
	assetsObj["skills"] = skillRows

	// 4. Memory pack
	if raw := strings.TrimSpace(opts.MemoryPack); raw != "" {
		packObj, srcPath, hexSum, err := p.resolveMemoryPackAsset(raw, checkOverlap)
		if err != nil {
			return err
		}
		resolved.memoryPackSrc = srcPath
		resolved.memoryPackSum = hexSum
		assetsObj["memory_pack"] = packObj
	}

	cpOpts := AssetOptions{
		Researcher: strings.TrimSpace(opts.Researcher),
		Experience: slices.Clone(opts.Experience),
		Skills:     slices.Clone(opts.Skills),
		MemoryPack: strings.TrimSpace(opts.MemoryPack),
	}
	p.assetOpts = &cpOpts
	p.resolvedAssets = resolved
	p.Inputs["assets"] = assetsObj
	p.Summary["assets"] = assetsObj
	digest, err := identity.Digest(p.Inputs)
	if err != nil {
		return err
	}
	p.ID = digest
	p.Summary["plan_id"] = digest
	return nil
}

type forbiddenAsset struct{ name, path string }

func (p *Plan) forbiddenAssetPaths() ([]forbiddenAsset, error) {
	out := []forbiddenAsset{}
	if p.Project == nil || p.Project.Root == "" {
		return out, nil
	}
	root := p.Project.Root
	rel := func(v string) string {
		if v == "" || filepath.IsAbs(v) {
			return v
		}
		return filepath.Join(root, v)
	}
	add := func(name, raw string) error {
		if strings.TrimSpace(raw) == "" {
			return nil
		}
		abs, err := filepath.Abs(raw)
		if err != nil {
			return err
		}
		out = append(out, forbiddenAsset{name, filepath.Clean(abs)})
		return nil
	}
	for _, item := range []struct{ name, path string }{
		{"project private files", filepath.Join(root, "private")},
		{"project qualification", filepath.Join(root, "task-check")},
		{"project configuration", filepath.Join(root, "project.toml")},
		{"project site", filepath.Join(root, "site.toml")},
		{"task labels", rel(p.Project.Tasks.Labels)},
		{"grading rule", rel(p.Project.Evaluation.Rule)},
		{"wrong sample", rel(p.Project.Evaluation.Wrong)},
	} {
		if err := add(item.name, item.path); err != nil {
			return nil, err
		}
	}
	if p.Project.Tasks.Table != nil {
		if err := add("reserved task table", rel(p.Project.Tasks.Table.Reserved)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func assetPathOverlaps(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	sep := string(filepath.Separator)
	return strings.HasPrefix(a, b+sep) || strings.HasPrefix(b, a+sep)
}

func (p *Plan) priorExperimentStates() []struct{ id, state string } {
	base := filepath.Join(p.Project.Root, ".hb", "experiments")
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	names := []string{}
	for _, e := range entries {
		if e.IsDir() && experimentPattern.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	out := make([]struct{ id, state string }, 0, len(names))
	for _, n := range names {
		out = append(out, struct{ id, state string }{n, filepath.Join(base, n, "state")})
	}
	return out
}

func (p *Plan) resolveResearcherAsset(raw string, checkOverlap func(string, string) error) (Object, string, string, error) {
	if assetResearcherVer.MatchString(raw) {
		for _, exp := range p.priorExperimentStates() {
			dir := filepath.Join(exp.state, "researcher/versions", raw)
			if _, err := os.Lstat(dir); err != nil {
				continue
			}
			hash, ok := verifyRecordedResearcherInState(exp.state, raw)
			if !ok {
				continue
			}
			return Object{
				"version":           raw,
				"hash":              "sha256:" + hash,
				"source_experiment": exp.id,
			}, dir, hash, nil
		}
		return nil, "", "", fmt.Errorf("no verified researcher %s found in prior experiments", raw)
	}
	expanded, err := expandTildePath(raw)
	if err != nil {
		return nil, "", "", err
	}
	clean, err := skills.PathWithoutLinks(expanded)
	if err != nil {
		return nil, "", "", fmt.Errorf("researcher directory: %w", err)
	}
	if err := checkOverlap("researcher", clean); err != nil {
		return nil, "", "", err
	}
	hash, err := validateAssetResearcherDir(clean)
	if err != nil {
		return nil, "", "", err
	}
	ver := "r0"
	row := Object{"version": ver, "hash": "sha256:" + hash}
	// Check if directory came from a researcher export package with manifest.json
	if mf, err := os.ReadFile(filepath.Join(clean, "manifest.json")); err == nil {
		var m Object
		if json.Unmarshal(mf, &m) == nil && m["kind"] == "researcher_package" {
			if mv, _ := m["version"].(string); assetResearcherVer.MatchString(mv) {
				row["version"] = mv
			}
			if src, _ := m["source_experiment"].(string); src != "" {
				row["source_experiment"] = src
			}
		}
	}
	return row, clean, hash, nil
}

func verifyRecordedResearcherInState(state, version string) (string, bool) {
	var recordedHash string
	_, err := ledger.Read(filepath.Join(state, "ledger"), func(e ledger.Record) error {
		if e.Kind != "researcher_saved" {
			return nil
		}
		val, err := identity.Decode(e.Data)
		if obj, ok := val.(Object); err == nil && ok && obj["version"] == version {
			recordedHash, _ = obj["hash"].(string)
		}
		return nil
	})
	if err != nil || len(recordedHash) != 64 {
		return "", false
	}
	dir := filepath.Join(state, "researcher/versions", version)
	got, err := validateAssetResearcherDir(dir)
	if err != nil || got != recordedHash {
		return "", false
	}
	return got, true
}

func validateAssetResearcherDir(clean string) (string, error) {
	info, err := os.Lstat(clean)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("researcher must be a real directory without links")
	}
	err = filepath.WalkDir(clean, func(file string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if file == clean {
			return nil
		}
		rel, err := filepath.Rel(clean, file)
		if err != nil {
			return err
		}
		name := entry.Name()
		if name == ".git" || name == "__pycache__" {
			return fmt.Errorf("exclude %s from researcher", name)
		}
		if skills.ExcludedName(name) {
			return errors.New("exclude credential files from researcher")
		}
		fi, err := entry.Info()
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return errors.New("researcher must not contain symbolic links")
		}
		if fi.IsDir() {
			return nil
		}
		if !fi.Mode().IsRegular() {
			return errors.New("researcher must contain only ordinary files")
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
			return errors.New("researcher must contain only unlinked files")
		}
		if rel == "start" {
			if os.Getenv("HB_TRUSTED_NATIVE") != "1" {
				return errors.New("custom researcher start requires HB_TRUSTED_NATIVE=1")
			}
			if fi.Mode()&0o111 == 0 {
				return errors.New("custom researcher start must be executable")
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	guidePath := filepath.Join(clean, "GUIDE.md")
	if gi, err := os.Lstat(guidePath); err == nil {
		if !gi.Mode().IsRegular() || gi.Size() > 32768 {
			return "", errors.New("GUIDE.md must be a regular UTF-8 file <= 32 KiB")
		}
		raw, err := os.ReadFile(guidePath)
		if err != nil || !utf8.Valid(raw) {
			return "", errors.New("GUIDE.md must be valid UTF-8")
		}
	}
	return identity.Tree(clean)
}

func (p *Plan) resolveExperienceAsset(raw string, checkOverlap func(string, string) error) (Object, resolvedExperienceAsset, error) {
	if assetExperienceVer.MatchString(raw) {
		for _, exp := range p.priorExperimentStates() {
			inspected, err := knowledge.Inspect(exp.state, raw)
			if err != nil {
				continue
			}
			hash, _ := inspected["hash"].(string)
			dir, _ := inspected["directory"].(string)
			if len(hash) != 64 || dir == "" {
				continue
			}
			return Object{
				"version":           raw,
				"hash":              "sha256:" + hash,
				"source_experiment": exp.id,
			}, resolvedExperienceAsset{version: raw, dir: dir, hash: hash, source: exp.id}, nil
		}
		return nil, resolvedExperienceAsset{}, fmt.Errorf("no verified experience %s found in prior experiments", raw)
	}
	expanded, err := expandTildePath(raw)
	if err != nil {
		return nil, resolvedExperienceAsset{}, err
	}
	clean, err := skills.PathWithoutLinks(expanded)
	if err != nil {
		return nil, resolvedExperienceAsset{}, fmt.Errorf("experience directory: %w", err)
	}
	if err := checkOverlap("experience", clean); err != nil {
		return nil, resolvedExperienceAsset{}, err
	}
	if st, ver, ok := knowledge.Source(clean); ok {
		inspected, err := knowledge.Inspect(st, ver)
		if err != nil {
			return nil, resolvedExperienceAsset{}, err
		}
		hash, _ := inspected["hash"].(string)
		srcExp := filepath.Base(filepath.Dir(st))
		row := Object{"version": ver, "hash": "sha256:" + hash}
		if srcExp != "" && srcExp != "." {
			row["source_experiment"] = srcExp
		}
		return row, resolvedExperienceAsset{version: ver, dir: clean, hash: hash, source: srcExp}, nil
	}
	files, err := knowledge.Inventory(clean)
	if err != nil {
		return nil, resolvedExperienceAsset{}, err
	}
	for _, f := range files {
		base := filepath.Base(fmt.Sprint(f["path"]))
		if skills.ExcludedName(base) {
			return nil, resolvedExperienceAsset{}, errors.New("exclude credential files from experience")
		}
	}
	hash, err := identity.Tree(clean)
	if err != nil {
		return nil, resolvedExperienceAsset{}, err
	}
	ver := skills.SanitizeName(filepath.Base(clean))
	if ver == "" {
		ver = "external"
	}
	return Object{"version": ver, "hash": "sha256:" + hash}, resolvedExperienceAsset{version: ver, dir: clean, hash: hash}, nil
}

func (p *Plan) resolveSkillAssets(raw string, checkOverlap func(string, string) error) ([]skills.Discovered, error) {
	expanded, err := expandTildePath(raw)
	if err != nil {
		return nil, err
	}
	if _, statErr := os.Lstat(expanded); statErr == nil {
		clean, err := filepath.Abs(expanded)
		if err != nil {
			return nil, err
		}
		if err := checkOverlap("skills", clean); err != nil {
			return nil, err
		}
		return skills.Discover(clean)
	}
	// Allow looking up a registered project skill by slug name in .hb/skills.
	if skills.ValidName(raw) {
		storeRoot := filepath.Join(p.Project.Root, ".hb", "skills")
		entries, err := skills.List(storeRoot)
		if err != nil {
			return nil, err
		}
		var best skills.Object
		for _, e := range entries {
			if e["name"] == raw {
				best = e
			}
		}
		if best != nil {
			ver, _ := best["version"].(int)
			dir := filepath.Join(storeRoot, "versions", raw, fmt.Sprintf("v%d", ver))
			hash := strings.TrimPrefix(fmt.Sprint(best["hash"]), "sha256:")
			return []skills.Discovered{{
				Name:   raw,
				Dir:    dir,
				Hash:   hash,
				Origin: "registry:" + raw,
			}}, nil
		}
	}
	return nil, fmt.Errorf("skill directory %q not found", raw)
}

func (p *Plan) resolveMemoryPackAsset(raw string, checkOverlap func(string, string) error) (Object, string, string, error) {
	expanded, err := expandTildePath(raw)
	if err != nil {
		return nil, "", "", err
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return nil, "", "", err
	}
	abs = filepath.Clean(abs)
	if err := checkOverlap("memory_pack", abs); err != nil {
		return nil, "", "", err
	}
	if skills.ExcludedName(filepath.Base(abs)) {
		return nil, "", "", errors.New("refusing credential filename as memory pack")
	}
	if _, err := skills.PathWithoutLinks(filepath.Dir(abs)); err != nil {
		return nil, "", "", errors.New("memory pack path must not contain symbolic links")
	}
	f, err := os.OpenFile(abs, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, "", "", fmt.Errorf("memory pack: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, "", "", errors.New("memory pack must be a regular file")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
		return nil, "", "", errors.New("memory pack must not have hard links")
	}
	if info.Size() > 4<<20 {
		return nil, "", "", errors.New("memory pack exceeds 4 MiB limit")
	}
	data, err := io.ReadAll(io.LimitReader(f, (4<<20)+1))
	if err != nil || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, "", "", errors.New("memory pack must be valid UTF-8 JSON")
	}
	if assetSecretPattern.Match(data) {
		return nil, "", "", errors.New("memory pack contains an embedded secret token")
	}
	decoded, err := identity.Decode(data)
	packMap, ok := decoded.(Object)
	if err != nil || !ok {
		return nil, "", "", errors.New("memory pack must be a JSON object")
	}
	fileSum := sha256.Sum256(data)
	hexSum := hex.EncodeToString(fileSum[:])
	packID, _ := packMap["pack_id"].(string)
	if strings.TrimSpace(packID) == "" {
		packID = "pack-" + hexSum[:12]
	}
	items := extractMemoryPackItems(packMap)
	return Object{
		"pack_id": packID,
		"hash":    "sha256:" + hexSum,
		"items":   items,
	}, abs, hexSum, nil
}

func extractMemoryPackItems(pack Object) []any {
	rawItems := []Object{}
	collect := func(v any) {
		list, ok := v.([]any)
		if !ok {
			return
		}
		for _, el := range list {
			m, ok := el.(Object)
			if !ok {
				continue
			}
			unwrapped := m
			for _, subKey := range []string{"memory", "principle", "case"} {
				if sub, ok := m[subKey].(Object); ok && len(sub) > 0 {
					merged := Object{}
					for k, val := range m {
						if k != subKey {
							merged[k] = val
						}
					}
					for k, val := range sub {
						merged[k] = val
					}
					unwrapped = merged
					break
				}
			}
			rawItems = append(rawItems, unwrapped)
		}
	}
	for _, key := range []string{"items", "strong", "constraints", "weak", "reference", "memories", "results"} {
		collect(pack[key])
	}
	if sections, ok := pack["sections"].(Object); ok {
		for _, key := range []string{"strong", "constraints", "weak", "reference", "items"} {
			collect(sections[key])
		}
	}
	out := make([]any, 0, len(rawItems))
	seen := map[string]bool{}
	for i, it := range rawItems {
		recID := ""
		for _, k := range []string{"record_id", "memory_id", "principle_id", "case_id", "target_id", "id"} {
			if s, _ := it[k].(string); strings.TrimSpace(s) != "" {
				recID = strings.TrimSpace(s)
				break
			}
		}
		if recID == "" {
			recID = fmt.Sprintf("item_%d", i+1)
		}
		content := ""
		for _, k := range []string{"content", "statement", "text", "summary"} {
			if s, _ := it[k].(string); s != "" {
				content = s
				break
			}
		}
		var body []byte
		if content != "" {
			body = []byte(content)
		} else {
			body, _ = identity.Canonical(it)
		}
		sum := sha256.Sum256(body)
		cHash := "sha256:" + hex.EncodeToString(sum[:])
		dedupeKey := recID + "@" + cHash
		if seen[dedupeKey] {
			continue
		}
		seen[dedupeKey] = true
		out = append(out, Object{
			"record_id":    recID,
			"content_hash": cHash,
		})
	}
	if len(out) == 0 {
		if txt, _ := pack["text"].(string); strings.TrimSpace(txt) != "" {
			recID, _ := pack["pack_id"].(string)
			if strings.TrimSpace(recID) == "" {
				recID = "pack_text"
			}
			sum := sha256.Sum256([]byte(txt))
			out = append(out, Object{
				"record_id":    strings.TrimSpace(recID),
				"content_hash": "sha256:" + hex.EncodeToString(sum[:]),
			})
		}
	}
	return out
}

func (p *Plan) freezeAssets(ctx context.Context, stage string) error {
	if p.resolvedAssets == nil {
		return nil
	}
	ra := p.resolvedAssets
	assetsRoot := filepath.Join(stage, "assets")
	if err := os.MkdirAll(assetsRoot, 0o700); err != nil {
		return err
	}
	if ra.researcherDir != "" {
		dest := filepath.Join(assetsRoot, "researcher")
		if err := copyAssetTree(ctx, ra.researcherDir, dest); err != nil {
			return err
		}
		if err := matchTree(dest, ra.researcherSum); err != nil {
			return err
		}
	}
	for i, exp := range ra.experiences {
		dest := filepath.Join(assetsRoot, "experience", fmt.Sprintf("%06d-%s", i, exp.version))
		if err := copyAssetTree(ctx, exp.dir, dest); err != nil {
			return err
		}
		if err := matchTree(dest, exp.hash); err != nil {
			return err
		}
	}
	for _, sk := range ra.skills {
		dest := filepath.Join(assetsRoot, "skills", sk.Name)
		if err := copyAssetTree(ctx, sk.Dir, dest); err != nil {
			return err
		}
		if err := matchTree(dest, sk.Hash); err != nil {
			return err
		}
	}
	if ra.memoryPackSrc != "" {
		dest := filepath.Join(assetsRoot, "memory_pack.json")
		if err := copyFile(ra.memoryPackSrc, dest); err != nil {
			return err
		}
		got, err := identity.File(dest)
		if err != nil || got != ra.memoryPackSum {
			return errors.New("PLAN_CHANGED: memory_pack differs from preview")
		}
	}
	return nil
}

func copyAssetTree(ctx context.Context, src, dest string) error {
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if path == src {
			return nil
		}
		if e.Name() == "__pycache__" || e.Name() == ".git" {
			if e.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if e.IsDir() {
			return os.MkdirAll(filepath.Join(dest, rel), 0o700)
		}
		return copyFile(path, filepath.Join(dest, rel))
	})
}

func expandTildePath(raw string) (string, error) {
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if raw == "~" {
			return home, nil
		}
		return filepath.Join(home, raw[2:]), nil
	}
	return raw, nil
}
