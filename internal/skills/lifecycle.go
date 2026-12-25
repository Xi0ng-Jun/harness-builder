package skills

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"harness-builder/internal/identity"
)

// SaveSpec describes a candidate skill to store in a registry root.
type SaveSpec struct {
	Name         string
	Description  string
	SourceDir    string
	Origin       Object
	Dependencies []string
	Scope        Object
	Evidence     []Object
}

// Save validates SourceDir and stores it as a "candidate" version under
// storeRoot (versions/<name>/v<N>/ and registry/<name>-v<N>.json). Saving the
// exact same (Name, Hash) twice is idempotent and returns created=false.
func Save(storeRoot string, spec SaveSpec) (Object, bool, error) {
	hash, fmName, fmDesc, err := ValidateDir(spec.SourceDir)
	if err != nil {
		return nil, false, err
	}
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		if ValidName(fmName) {
			name = fmName
		} else {
			name = SanitizeName(filepath.Base(spec.SourceDir))
		}
	}
	if !ValidName(name) {
		return nil, false, fmt.Errorf("invalid skill name %q (use lowercase letters, digits, hyphens)", name)
	}
	deps, err := cleanDependencies(spec.Dependencies)
	if err != nil {
		return nil, false, err
	}
	desc := strings.TrimSpace(spec.Description)
	if desc == "" {
		desc = fmDesc
	}
	absStore, err := filepath.Abs(storeRoot)
	if err != nil {
		return nil, false, err
	}
	absStore = filepath.Clean(absStore)

	existing, err := loadStoreEntries(absStore)
	if err != nil {
		return nil, false, err
	}
	prefixed := "sha256:" + hash
	maxVer := 0
	for _, item := range existing {
		if item["name"] != name {
			continue
		}
		v := entryVersion(item)
		if v > maxVer {
			maxVer = v
		}
		if item["hash"] == prefixed {
			if err := verifyStoredSkill(absStore, name, v, hash); err != nil {
				return nil, false, err
			}
			return item, false, nil
		}
	}
	nextVer := maxVer + 1
	verLabel := fmt.Sprintf("v%d", nextVer)
	versionsParent := filepath.Join(absStore, "versions", name)
	regDir := filepath.Join(absStore, "registry")
	for _, dir := range []string{versionsParent, regDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, false, err
		}
	}
	tmp, err := os.MkdirTemp(versionsParent, ".incoming-")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(tmp)
	if err := os.CopyFS(tmp, os.DirFS(spec.SourceDir)); err != nil {
		return nil, false, err
	}
	if got, _, _, err := ValidateDir(tmp); err != nil || got != hash {
		return nil, false, errors.New("skill changed while saving")
	}
	targetTree := filepath.Join(versionsParent, verLabel)
	if err := os.Rename(tmp, targetTree); err != nil {
		return nil, false, err
	}
	if err := sealTree(targetTree); err != nil {
		return nil, false, err
	}
	origin := spec.Origin
	if origin == nil {
		origin = Object{}
	}
	scope := spec.Scope
	if scope == nil {
		scope = Object{}
	}
	ev := make([]any, 0, len(spec.Evidence))
	for _, e := range spec.Evidence {
		if e != nil {
			ev = append(ev, e)
		}
	}
	entry := Object{
		"schema_version": 1,
		"name":           name,
		"version":        nextVer,
		"hash":           prefixed,
		"status":         "candidate",
		"origin":         origin,
		"dependencies":   deps,
		"scope":          scope,
		"evidence":       ev,
		"created_at":     time.Now().UTC().Format(time.RFC3339),
	}
	if desc != "" {
		entry["description"] = desc
	}
	regPath := filepath.Join(regDir, fmt.Sprintf("%s-v%d.json", name, nextVer))
	if err := writeJSONAtomic(regPath, entry); err != nil {
		return nil, false, err
	}
	return entry, true, nil
}

// List reads and hash-verifies all registered skill versions across storeRoots,
// overlaying any promotion records and active pointers.
func List(storeRoots ...string) ([]Object, error) {
	out := []Object{}
	seen := map[string]bool{}
	for _, root := range storeRoots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		abs = filepath.Clean(abs)
		if _, err := os.Lstat(abs); errors.Is(err, os.ErrNotExist) {
			continue
		}
		entries, err := loadStoreEntriesWithStatus(abs)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			key := fmt.Sprintf("%s@%d@%s", e["name"], entryVersion(e), e["hash"])
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		ni, _ := out[i]["name"].(string)
		nj, _ := out[j]["name"].(string)
		if ni != nj {
			return ni < nj
		}
		return entryVersion(out[i]) < entryVersion(out[j])
	})
	return out, nil
}

// Export writes dest/<name>/ (the unpolluted Agent Skills directory) and
// dest/skill.json (the sidecar registry entry). dest must be empty or new.
func Export(storeRoots []string, name, dest string) (Object, error) {
	if !ValidName(name) {
		return nil, fmt.Errorf("invalid skill name %q", name)
	}
	if strings.TrimSpace(dest) == "" {
		return nil, errors.New("skill export requires a destination directory")
	}
	if strings.HasPrefix(dest, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		dest = filepath.Join(home, dest[2:])
	}
	target, err := filepath.Abs(dest)
	if err != nil {
		return nil, err
	}
	target = filepath.Clean(target)
	if target == string(filepath.Separator) {
		return nil, errors.New("skill export requires a dedicated directory")
	}
	var chosen Object
	var chosenDir string
	for _, root := range storeRoots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		abs = filepath.Clean(abs)
		if target == abs || strings.HasPrefix(target, abs+string(filepath.Separator)) || strings.HasPrefix(abs, target+string(filepath.Separator)) {
			return nil, errors.New("skill export overlaps skill registry")
		}
		if _, err := os.Lstat(abs); errors.Is(err, os.ErrNotExist) {
			continue
		}
		entries, err := loadStoreEntriesWithStatus(abs)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e["name"] != name {
				continue
			}
			v := entryVersion(e)
			dir := filepath.Join(abs, "versions", name, fmt.Sprintf("v%d", v))
			if chosen == nil || (e["status"] == "active" && chosen["status"] != "active") ||
				(e["status"] == chosen["status"] && v > entryVersion(chosen)) {
				chosen = e
				chosenDir = dir
			}
		}
	}
	if chosen == nil {
		return nil, fmt.Errorf("no registered skill %q", name)
	}
	existed := false
	if info, err := os.Lstat(target); err == nil {
		existed = true
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, errors.New("expected a real export directory")
		}
		items, err := os.ReadDir(target)
		if err != nil {
			return nil, err
		}
		if len(items) > 0 {
			return nil, errors.New("export requires an empty or new directory")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp(filepath.Dir(target), ".skill-export-")
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(stage)
		}
	}()
	skillDest := filepath.Join(stage, name)
	if err := os.MkdirAll(skillDest, 0o700); err != nil {
		return nil, err
	}
	if err := os.CopyFS(skillDest, os.DirFS(chosenDir)); err != nil {
		return nil, err
	}
	wantHex := strings.TrimPrefix(fmt.Sprint(chosen["hash"]), "sha256:")
	if got, err := identity.Tree(skillDest); err != nil || got != wantHex {
		return nil, errors.New("exported skill differs from recorded hash")
	}
	if err := writeJSONAtomic(filepath.Join(stage, "skill.json"), chosen); err != nil {
		return nil, err
	}
	if !existed {
		if err := os.Rename(stage, target); err != nil {
			return nil, err
		}
	} else {
		for _, item := range []string{name, "skill.json"} {
			if err := os.Rename(filepath.Join(stage, item), filepath.Join(target, item)); err != nil {
				_ = os.RemoveAll(filepath.Join(target, name))
				_ = os.Remove(filepath.Join(target, "skill.json"))
				return nil, err
			}
		}
		_ = os.Remove(stage)
	}
	committed = true
	return Object{
		"name":      name,
		"version":   entryVersion(chosen),
		"hash":      chosen["hash"],
		"status":    chosen["status"],
		"export":    target,
		"skill_dir": filepath.Join(target, name),
		"registry":  filepath.Join(target, "skill.json"),
	}, nil
}

// Promote records an explicit lifecycle transition (candidate -> validated ->
// active -> superseded/deprecated, or rejected) in promotions/ and updates the
// active.json pointer when toStatus == "active" (docs/io-contract.md §6).
func Promote(storeRoot, name string, version int, toStatus, reason string, evidence []Object) (Object, error) {
	if !ValidName(name) {
		return nil, fmt.Errorf("invalid skill name %q", name)
	}
	if !slices.Contains([]string{"validated", "active", "deprecated", "rejected"}, toStatus) {
		return nil, errors.New("status must be validated, active, deprecated or rejected")
	}
	absStore, err := filepath.Abs(storeRoot)
	if err != nil {
		return nil, err
	}
	absStore = filepath.Clean(absStore)
	entries, err := loadStoreEntriesWithStatus(absStore)
	if err != nil {
		return nil, err
	}
	var target Object
	var prevActiveVer int
	for _, e := range entries {
		if e["name"] != name {
			continue
		}
		v := entryVersion(e)
		if e["status"] == "active" {
			prevActiveVer = v
		}
		if version == 0 && (target == nil || v > entryVersion(target)) {
			target = e
		} else if v == version {
			target = e
		}
	}
	if target == nil {
		return nil, fmt.Errorf("no registered skill %q (version %d)", name, version)
	}
	ver := entryVersion(target)
	fromStatus, _ := target["status"].(string)
	promoDir := filepath.Join(absStore, "promotions")
	if err := os.MkdirAll(promoDir, 0o700); err != nil {
		return nil, err
	}
	existingPromos, _ := os.ReadDir(promoDir)
	seq := len(existingPromos) + 1
	ev := make([]any, 0, len(evidence))
	for _, item := range evidence {
		if item != nil {
			ev = append(ev, item)
		}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	record := Object{
		"schema_version": 1,
		"kind":           "skill_promotion",
		"object":         "skill",
		"name":           name,
		"from_version":   prevActiveVer,
		"to_version":     ver,
		"hash":           target["hash"],
		"from_status":    fromStatus,
		"to_status":      toStatus,
		"reason":         strings.TrimSpace(reason),
		"evidence":       ev,
		"created_at":     now,
	}
	promoName := fmt.Sprintf("%06d-%s-v%d.json", seq, name, ver)
	promoPath := filepath.Join(promoDir, promoName)
	if err := writeJSONAtomic(promoPath, record); err != nil {
		return nil, err
	}
	if err := updateActivePointer(absStore, name, ver, fmt.Sprint(target["hash"]), toStatus, promoName, now); err != nil {
		return nil, err
	}
	record["promotion_file"] = promoPath
	return record, nil
}

func updateActivePointer(absStore, name string, ver int, hash, toStatus, promoFile, now string) error {
	activePath := filepath.Join(absStore, "active.json")
	activeMap := Object{}
	if raw, err := readRegular(activePath, 256*1024); err == nil {
		var doc Object
		if json.Unmarshal(raw, &doc) == nil {
			if m, ok := doc["active"].(map[string]any); ok {
				activeMap = m
			}
		}
	}
	if toStatus == "active" {
		activeMap[name] = Object{
			"version":    ver,
			"hash":       hash,
			"promotion":  promoFile,
			"updated_at": now,
		}
	} else if cur, ok := activeMap[name].(map[string]any); ok && entryVersion(cur) == ver {
		delete(activeMap, name)
	}
	doc := Object{"schema_version": 1, "active": activeMap}
	return writeJSONAtomic(activePath, doc)
}

func loadStoreEntries(absStore string) ([]Object, error) {
	regDir := filepath.Join(absStore, "registry")
	items, err := os.ReadDir(regDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name() < items[j].Name() })
	out := []Object{}
	for _, it := range items {
		if it.IsDir() || !strings.HasSuffix(it.Name(), ".json") {
			continue
		}
		raw, err := readRegular(filepath.Join(regDir, it.Name()), 256*1024)
		if err != nil {
			return nil, err
		}
		var obj Object
		if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
			return nil, fmt.Errorf("invalid skill registry entry %s", it.Name())
		}
		name, _ := obj["name"].(string)
		ver := entryVersion(obj)
		hash := strings.TrimPrefix(fmt.Sprint(obj["hash"]), "sha256:")
		if !ValidName(name) || ver <= 0 || len(hash) != 64 {
			return nil, fmt.Errorf("malformed skill registry entry %s", it.Name())
		}
		if err := verifyStoredSkill(absStore, name, ver, hash); err != nil {
			return nil, err
		}
		out = append(out, obj)
	}
	return out, nil
}

func loadStoreEntriesWithStatus(absStore string) ([]Object, error) {
	entries, err := loadStoreEntries(absStore)
	if err != nil || len(entries) == 0 {
		return entries, err
	}
	statusByKey := map[string]string{}
	promoDir := filepath.Join(absStore, "promotions")
	if items, err := os.ReadDir(promoDir); err == nil {
		sort.Slice(items, func(i, j int) bool { return items[i].Name() < items[j].Name() })
		for _, it := range items {
			if it.IsDir() || !strings.HasSuffix(it.Name(), ".json") {
				continue
			}
			raw, err := readRegular(filepath.Join(promoDir, it.Name()), 256*1024)
			if err != nil {
				continue
			}
			var p Object
			if json.Unmarshal(raw, &p) != nil {
				continue
			}
			name, _ := p["name"].(string)
			ver := intFromAny(p["to_version"])
			to, _ := p["to_status"].(string)
			if to == "active" {
				for k, v := range statusByKey {
					if strings.HasPrefix(k, name+"@") && v == "active" {
						statusByKey[k] = "superseded"
					}
				}
			}
			if name != "" && ver > 0 && to != "" {
				statusByKey[fmt.Sprintf("%s@%d", name, ver)] = to
			}
		}
	}
	activeVer := map[string]int{}
	if raw, err := readRegular(filepath.Join(absStore, "active.json"), 256*1024); err == nil {
		var doc Object
		if json.Unmarshal(raw, &doc) == nil {
			if act, ok := doc["active"].(map[string]any); ok {
				for name, row := range act {
					if m, ok := row.(map[string]any); ok {
						activeVer[name] = entryVersion(m)
					}
				}
			}
		}
	}
	for _, e := range entries {
		name, _ := e["name"].(string)
		ver := entryVersion(e)
		key := fmt.Sprintf("%s@%d", name, ver)
		if st, ok := statusByKey[key]; ok {
			e["status"] = st
		}
		if av, ok := activeVer[name]; ok {
			if av == ver {
				e["status"] = "active"
			} else if e["status"] == "active" {
				e["status"] = "superseded"
			}
		}
	}
	return entries, nil
}

func verifyStoredSkill(absStore, name string, version int, wantHex string) error {
	dir := filepath.Join(absStore, "versions", name, fmt.Sprintf("v%d", version))
	got, _, _, err := ValidateDir(dir)
	if err != nil {
		return fmt.Errorf("skill %s v%d invalid: %w", name, version, err)
	}
	if got != wantHex {
		return fmt.Errorf("skill %s v%d differs from recorded hash", name, version)
	}
	return nil
}

func cleanDependencies(deps []string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, d := range deps {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if len(d) > 64 || strings.ContainsAny(d, " \t\r\n;|&$`<>") {
			return nil, fmt.Errorf("invalid dependency name %q", d)
		}
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out, nil
}

func sealTree(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.Chmod(p, 0o700)
		}
		return os.Chmod(p, info.Mode().Perm()&0o500|0o400)
	})
}

func writeJSONAtomic(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-json-")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}

func entryVersion(m Object) int {
	return intFromAny(m["version"])
}

func intFromAny(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		n, _ := strconv.Atoi(x.String())
		return n
	}
	return 0
}
