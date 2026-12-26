package experiment

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"

	"harness-builder/internal/identity"
	"harness-builder/internal/knowledge"
	"harness-builder/internal/ledger"
)

// L0 experience records are unverified notes distilled from a verified
// knowledge snapshot. Keep the exported confidence deliberately conservative
// until a memory service or reviewer promotes them.
const (
	experienceExportConfidence = 0.5
	experienceTitleLimit       = 120
	experienceContentLimit     = 8000
	experienceReadLimit        = 1 << 20
)

var experienceExportVersion = regexp.MustCompile(`^e[0-9]+$`)

type experienceSaved struct {
	version string
	seq     int
	meta    Object
}

type experienceExportDataset struct {
	experiment string
	project    string
	records    []Object
}

// ExportExperienceOptions controls how an experience export is assembled.
// IncludeDelivered additionally harvests read-only L0 notes from the
// experiment's delivered workspace, researcher guide and harness manifest.
type ExportExperienceOptions struct {
	Version          string
	IncludeDelivered bool
}

type experienceManifest struct {
	SchemaVersion int    `json:"schema_version"`
	Kind          string `json:"kind"`
	Experiment    string `json:"experiment"`
	Version       string `json:"version"`
	Records       int    `json:"records"`
	RecordsSHA256 string `json:"records_sha256"`
	Created       string `json:"created"`
}

// ExperienceRecords returns the L0 MemoryRecord-shaped records for all
// recorded experience snapshots. It only reads state.
func ExperienceRecords(state string) ([]Object, error) {
	resolved, err := resolveExperienceState(state)
	if err != nil {
		return nil, err
	}
	dataset, err := loadExperienceExport(resolved, "")
	if err != nil {
		return nil, err
	}
	return dataset.records, nil
}

// ExportExperience writes DIR/manifest.json and DIR/records.jsonl. version
// selects one eN snapshot; an empty version (or "all") exports every recorded
// snapshot. State is never modified and dest must be empty or nonexistent.
func ExportExperience(state, dest, version string) (Object, error) {
	return ExportExperienceWithOptions(state, dest, ExportExperienceOptions{Version: version})
}

// ExportExperienceWithOptions is ExportExperience with explicit options.
func ExportExperienceWithOptions(state, dest string, opts ExportExperienceOptions) (Object, error) {
	version := opts.Version
	resolved, err := resolveExperienceState(state)
	if err != nil {
		return nil, err
	}
	target, existed, err := experienceExportTarget(resolved, dest)
	if err != nil {
		return nil, err
	}
	dataset, err := loadExperienceExport(resolved, version)
	if err != nil {
		return nil, err
	}
	if opts.IncludeDelivered {
		extra, err := experienceDeliveredRecords(resolved, dataset)
		if err != nil {
			return nil, err
		}
		dataset.records = append(dataset.records, extra...)
	}
	var body bytes.Buffer
	for _, record := range dataset.records {
		raw, err := json.Marshal(record)
		if err != nil {
			return nil, err
		}
		body.Write(raw)
		body.WriteByte('\n')
	}
	records := body.Bytes()
	sum := sha256.Sum256(records)
	label := version
	if label == "" || label == "all" {
		label = "all"
	}
	manifest := experienceManifest{
		SchemaVersion: 1,
		Kind:          "experience_export",
		Experiment:    dataset.experiment,
		Version:       label,
		Records:       len(dataset.records),
		RecordsSHA256: "sha256:" + hex.EncodeToString(sum[:]),
		Created:       time.Now().UTC().Format(time.RFC3339),
	}
	manifestRaw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	manifestRaw = append(manifestRaw, '\n')
	if err = writeExperienceExport(target, existed, records, manifestRaw); err != nil {
		return nil, err
	}
	return Object{
		"schema_version": 1,
		"stage":          "experience_export",
		"ready":          true,
		"issues":         []any{},
		"next_action":    "review_export",
		"export":         target,
		"manifest":       filepath.Join(target, "manifest.json"),
		"records":        len(dataset.records),
		"version":        label,
	}, nil
}

func resolveExperienceState(state string) (string, error) {
	abs, err := filepath.Abs(state)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	real, err := filepath.EvalSymlinks(abs)
	if err != nil || real != abs {
		return "", errors.New("No experiment history here")
	}
	info, err := os.Lstat(abs)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("No experiment history here")
	}
	return abs, nil
}

func loadExperienceExport(state, wantVersion string) (experienceExportDataset, error) {
	if wantVersion != "" && wantVersion != "all" && !experienceExportVersion.MatchString(wantVersion) {
		return experienceExportDataset{}, errors.New("No recorded experience with this name")
	}
	saves, ledgerExperiment, scenarioSeen, ledgerScenario, err := readExperienceLedger(state)
	if err != nil {
		return experienceExportDataset{}, err
	}
	seen := map[string]bool{}
	for _, save := range saves {
		if !experienceExportVersion.MatchString(save.version) {
			return experienceExportDataset{}, errors.New("invalid recorded experience version")
		}
		if seen[save.version] {
			return experienceExportDataset{}, errors.New("duplicate experience version")
		}
		seen[save.version] = true
	}
	sort.SliceStable(saves, func(i, j int) bool {
		return experienceVersionNumber(saves[i].version) < experienceVersionNumber(saves[j].version)
	})
	if wantVersion != "" && wantVersion != "all" {
		matched := make([]experienceSaved, 0, 1)
		for _, save := range saves {
			if save.version == wantVersion {
				matched = append(matched, save)
			}
		}
		if len(matched) == 0 {
			return experienceExportDataset{}, fmt.Errorf("No recorded snapshot '%s'", wantVersion)
		}
		saves = matched
	}
	scenarioCfg := experienceScenarioFileConfig(state)
	if scenarioCfg == nil {
		scenarioCfg = ledgerScenario
	}
	experiment := strings.TrimSpace(ledgerExperiment)
	if experiment == "" {
		if scenarioSeen || experienceHasFrozenScenario(state) || scenarioCfg != nil {
			experiment = "scenario"
		} else {
			experiment = experiencePathExperiment(state)
		}
	}
	project := experienceProjectName(state, scenarioCfg)
	records := make([]Object, 0, len(saves))
	for _, save := range saves {
		row, err := knowledge.Verify(state, save.meta)
		if err != nil {
			return experienceExportDataset{}, err
		}
		record, err := experienceMemoryRecord(experiment, project, save, row)
		if err != nil {
			return experienceExportDataset{}, err
		}
		records = append(records, record)
	}
	return experienceExportDataset{experiment: experiment, project: project, records: records}, nil
}

func readExperienceLedger(state string) ([]experienceSaved, string, bool, Object, error) {
	var saves []experienceSaved
	var experiment string
	var scenarioSeen bool
	var scenario Object
	_, err := ledger.Read(filepath.Join(state, "ledger"), func(e ledger.Record) error {
		switch e.Kind {
		case "experience_saved":
			value, err := identity.Decode(e.Data)
			data, ok := value.(Object)
			if err != nil || !ok {
				return errors.New("invalid experience event")
			}
			version, _ := data["version"].(string)
			saves = append(saves, experienceSaved{version: version, seq: e.Seq, meta: data})
		case "experiment_started":
			var start struct {
				Experiment struct {
					ID string `json:"id"`
				} `json:"experiment"`
			}
			if json.Unmarshal(e.Data, &start) == nil && strings.TrimSpace(start.Experiment.ID) != "" && experiment == "" {
				experiment = strings.TrimSpace(start.Experiment.ID)
			}
		case "scenario":
			scenarioSeen = true
			value, err := identity.Decode(e.Data)
			if data, ok := value.(Object); err == nil && ok {
				if cfg, ok := data["config"].(Object); ok && scenario == nil {
					scenario = cfg
				}
			}
		}
		return nil
	})
	if errors.Is(err, ledger.ErrMissing) {
		return nil, "", false, nil, nil
	}
	if err != nil {
		return nil, "", false, nil, err
	}
	return saves, experiment, scenarioSeen, scenario, nil
}

func experienceMemoryRecord(experiment, project string, save experienceSaved, row Object) (Object, error) {
	record := Object{
		"record_id": fmt.Sprintf("hb-%s-%s", experiment, save.version),
	}
	if own := strings.TrimSpace(experienceString(row, "project")); own != "" {
		project = own
	}
	if project != "" {
		record["project"] = project
	}
	kind := strings.TrimSpace(experienceString(row, "experience_type"))
	if kind == "" {
		kind = "note"
	}
	record["experience_type"] = kind
	directory := experienceString(row, "directory")
	files := experienceFilesList(row["files"])
	title, content, err := experienceNote(row, directory, files)
	if err != nil {
		return nil, err
	}
	if title != "" {
		record["title"] = title
	}
	if ownTitle := strings.TrimSpace(experienceString(row, "title")); ownTitle != "" {
		record["title"] = experienceLimitRunes(ownTitle, experienceTitleLimit)
	}
	record["content"] = content
	record["tags"] = []any{}
	if tags, ok := row["tags"].([]any); ok {
		record["tags"] = tags
	}
	for _, optKey := range []string{"trigger", "error_signature", "resolution", "granularity", "step_ref", "run_id"} {
		if val := strings.TrimSpace(experienceString(row, optKey)); val != "" {
			record[optKey] = val
		}
	}
	for _, sliceKey := range []string{"task_type", "steps"} {
		if list, ok := row[sliceKey].([]any); ok && len(list) > 0 {
			record[sliceKey] = list
		}
	}
	for _, objKey := range []string{"tool", "applies_when"} {
		if obj, ok := row[objKey].(Object); ok && len(obj) > 0 {
			record[objKey] = obj
		}
	}
	hash := strings.TrimSpace(experienceString(row, "hash"))
	if !strings.HasPrefix(hash, "sha256:") {
		hash = "sha256:" + hash
	}
	evidence := []any{Object{
		"experiment": experiment,
		"record":     save.seq,
		"hash":       hash,
	}}
	if propEv, ok := row["proposal_evidence"].([]any); ok && len(propEv) > 0 {
		evidence = propEv
	}
	record["evidence"] = evidence
	record["confidence"] = experienceExportConfidence
	if conf, ok := practiceNumber(row["confidence"]); ok && conf > 0 && conf <= 1 {
		record["confidence"] = conf
	}
	record["verified"] = false
	record["source_experiment"] = experiment
	if created := strings.TrimSpace(experienceString(row, "created")); created != "" {
		record["created_at"] = created
	} else if created := strings.TrimSpace(experienceString(row, "created_at")); created != "" {
		record["created_at"] = created
	}
	return record, nil
}

func experienceFilesList(raw any) []Object {
	switch list := raw.(type) {
	case []Object:
		return list
	case []any:
		out := make([]Object, 0, len(list))
		for _, item := range list {
			if obj, ok := item.(Object); ok {
				out = append(out, obj)
			}
		}
		return out
	default:
		return nil
	}
}

func experienceNote(row Object, directory string, files []Object) (string, string, error) {
	if note := experienceString(row, "note"); strings.TrimSpace(note) != "" {
		return experienceLimitRunes(experienceFirstLine(note), experienceTitleLimit),
			experienceLimitRunes(note, experienceContentLimit), nil
	}
	paths := make([]string, 0, len(files))
	seen := map[string]bool{}
	for _, file := range files {
		path, _ := file["path"].(string)
		if path == "" || seen[path] || !filepath.IsLocal(filepath.FromSlash(path)) {
			continue
		}
		seen[path] = true
		paths = append(paths, path)
	}
	sort.Strings(paths)
	guide := ""
	for _, path := range paths {
		if path == "GUIDE.md" {
			guide = path
			break
		}
	}
	if guide != "" {
		raw, err := experienceReadFile(filepath.Join(directory, filepath.FromSlash(guide)), experienceReadLimit)
		if err != nil {
			return "", "", err
		}
		text := strings.ToValidUTF8(string(raw), "\uFFFD")
		if strings.TrimSpace(text) != "" {
			return experienceLimitRunes(experienceGuideTitle(text), experienceTitleLimit),
				experienceLimitRunes(text, experienceContentLimit), nil
		}
	}
	parts := []string{}
	for _, path := range paths {
		if path == guide {
			continue
		}
		raw, err := experienceReadFile(filepath.Join(directory, filepath.FromSlash(path)), experienceReadLimit)
		if err != nil {
			return "", "", err
		}
		if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
			continue
		}
		if text := strings.TrimSpace(string(raw)); text != "" {
			parts = append(parts, text)
		}
	}
	content := strings.Join(parts, "\n\n")
	if content == "" {
		return "", "", nil
	}
	return experienceLimitRunes(experienceFirstLine(content), experienceTitleLimit),
		experienceLimitRunes(content, experienceContentLimit), nil
}

func experienceFirstLine(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	for _, line := range strings.Split(text, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func experienceGuideTitle(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for i, line := range lines {
		if !strings.EqualFold(strings.TrimSpace(line), "# Observation") {
			continue
		}
		for _, next := range lines[i+1:] {
			trimmed := strings.TrimSpace(next)
			if trimmed == "" {
				continue
			}
			if strings.HasPrefix(trimmed, "## ") {
				break
			}
			return trimmed
		}
		break
	}
	return experienceFirstLine(text)
}

func experienceLimitRunes(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit])
}

func experienceString(row Object, key string) string {
	value, _ := row[key].(string)
	return value
}

func experienceVersionNumber(version string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(version, "e"))
	if err != nil {
		return 0
	}
	return n
}

func experiencePathExperiment(state string) string {
	base := filepath.Base(state)
	parent := filepath.Base(filepath.Dir(state))
	candidate := base
	switch {
	case base == "state":
		candidate = parent
	case parent == "rounds":
		candidate = base
	}
	if candidate == "" || candidate == "." || candidate == string(filepath.Separator) {
		return "experiment"
	}
	return candidate
}

func experienceHasFrozenScenario(state string) bool {
	info, err := os.Lstat(filepath.Join(state, "frozen", "scenario"))
	return err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

func experienceScenarioFileConfig(state string) Object {
	for _, rel := range []string{"frozen/scenario/scenario.json", "frozen/scenario/config.json", "frozen/config.json"} {
		raw, err := experienceReadFile(filepath.Join(state, filepath.FromSlash(rel)), experienceReadLimit)
		if err != nil {
			continue
		}
		value, err := identity.Decode(raw)
		if cfg, ok := value.(Object); err == nil && ok {
			if experienceConfigName(cfg) != "" {
				return cfg
			}
		}
	}
	return nil
}

func experienceConfigName(cfg Object) string {
	if cfg == nil {
		return ""
	}
	for _, key := range []string{"project", "name"} {
		switch value := cfg[key].(type) {
		case string:
			if name := strings.TrimSpace(value); name != "" {
				return name
			}
		case Object:
			if name := strings.TrimSpace(experienceString(value, "name")); name != "" {
				return name
			}
		}
	}
	return ""
}

func experienceProjectName(state string, scenarioCfg Object) string {
	if name := experienceConfigName(scenarioCfg); name != "" {
		return name
	}
	for dir := state; ; dir = filepath.Dir(dir) {
		path := filepath.Join(dir, "project.toml")
		raw, err := experienceReadFile(path, experienceReadLimit)
		if err == nil {
			var cfg struct {
				Name string `toml:"name"`
			}
			if toml.Unmarshal(raw, &cfg) == nil {
				if name := strings.TrimSpace(cfg.Name); name != "" {
					return name
				}
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
	}
	parts := strings.Split(filepath.ToSlash(state), "/")
	for i := len(parts) - 1; i > 0; i-- {
		if parts[i] == ".hb" {
			if name := parts[i-1]; name != "" && name != "." {
				return name
			}
		}
	}
	base := filepath.Base(state)
	if base == "state" {
		if parent := filepath.Base(filepath.Dir(state)); parent != "" && parent != "." && parent != string(filepath.Separator) {
			return parent
		}
	}
	if base != "" && base != "." && base != string(filepath.Separator) {
		return base
	}
	return ""
}

func experienceReadFile(path string, limit int64) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular file")
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink != 1 {
		return nil, errors.New("expected a regular file without links")
	}
	return io.ReadAll(io.LimitReader(file, limit))
}

func experienceExportTarget(state, dest string) (string, bool, error) {
	if strings.TrimSpace(dest) == "" {
		return "", false, errors.New("export requires a directory")
	}
	if strings.HasPrefix(dest, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false, err
		}
		dest = filepath.Join(home, dest[2:])
	}
	target, err := filepath.Abs(dest)
	if err != nil {
		return "", false, err
	}
	target = filepath.Clean(target)
	if target == string(filepath.Separator) {
		return "", false, errors.New("export requires a dedicated directory")
	}
	if target == state || strings.HasPrefix(target, state+string(filepath.Separator)) || strings.HasPrefix(state, target+string(filepath.Separator)) {
		return "", false, errors.New("export overlaps experiment state")
	}
	existed := false
	info, err := os.Lstat(target)
	if err == nil {
		existed = true
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", false, errors.New("expected a real export directory")
		}
		entries, err := os.ReadDir(target)
		if err != nil {
			return "", false, err
		}
		if len(entries) > 0 {
			return "", false, errors.New("export requires an empty or new directory")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	return target, existed, nil
}

func writeExperienceExport(target string, existed bool, records, manifest []byte) error {
	parent := filepath.Dir(target)
	created, err := experienceMakeParents(parent)
	if err != nil {
		return err
	}
	cleanupParents := func() {
		for i := len(created) - 1; i >= 0; i-- {
			_ = os.Remove(created[i])
		}
	}
	tmp, err := os.MkdirTemp(parent, ".experience-export-")
	if err != nil {
		cleanupParents()
		return err
	}
	moved := false
	defer func() {
		if !moved {
			_ = os.RemoveAll(tmp)
		}
	}()
	if err = os.WriteFile(filepath.Join(tmp, "records.jsonl"), records, 0600); err != nil {
		cleanupParents()
		return err
	}
	if err = os.WriteFile(filepath.Join(tmp, "manifest.json"), manifest, 0600); err != nil {
		cleanupParents()
		return err
	}
	if !existed {
		if err = os.Rename(tmp, target); err != nil {
			cleanupParents()
			return err
		}
		moved = true
		return nil
	}
	movedNames := []string{}
	for _, name := range []string{"records.jsonl", "manifest.json"} {
		if err = os.Rename(filepath.Join(tmp, name), filepath.Join(target, name)); err != nil {
			for _, done := range movedNames {
				_ = os.Remove(filepath.Join(target, done))
			}
			cleanupParents()
			return err
		}
		movedNames = append(movedNames, name)
	}
	_ = os.Remove(tmp)
	moved = true
	return nil
}

func experienceMakeParents(dir string) ([]string, error) {
	dir = filepath.Clean(dir)
	info, err := os.Lstat(dir)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, errors.New("expected a real export parent directory")
		}
		return nil, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	parent := filepath.Dir(dir)
	if parent == dir {
		return nil, err
	}
	created, err := experienceMakeParents(parent)
	if err != nil {
		return nil, err
	}
	if err = os.Mkdir(dir, 0700); err != nil {
		for i := len(created) - 1; i >= 0; i-- {
			_ = os.Remove(created[i])
		}
		return nil, err
	}
	return append(created, dir), nil
}

// experienceDeliveredLedgerRef points at one ledger event for evidence.
type experienceDeliveredLedgerRef struct {
	version string
	seq     int
	hash    string
	created string
}

type experienceDeliveredLedger struct {
	researcher  *experienceDeliveredLedgerRef
	designated  *experienceDeliveredLedgerRef
	fallback    *experienceDeliveredLedgerRef
	harnessMeta map[string]string
}

// experienceDeliveredRecords harvests generic L0 notes from state that were
// not recorded as eN snapshots: workspace experience notes, the latest
// non-stock researcher guide, and the latest delivered harness manifest.
func experienceDeliveredRecords(state string, dataset experienceExportDataset) ([]Object, error) {
	experiment := dataset.experiment
	project := dataset.project
	taskIDs := experienceTaskIDs(state)
	clean := func(text string) string {
		return scrubArchiveString(experienceReplaceTaskIDs(text, taskIDs))
	}
	seenContent := map[string]bool{}
	for _, record := range dataset.records {
		if content, ok := record["content"].(string); ok {
			if trimmed := strings.TrimSpace(content); trimmed != "" {
				seenContent[trimmed] = true
			}
		}
	}
	events, err := readExperienceDeliveredLedger(state)
	if err != nil {
		return nil, err
	}
	records := []Object{}
	appendNote := func(id string, tags []any, title, content string, evidence Object, created string) {
		record := Object{
			"record_id":         id,
			"experience_type":   "note",
			"title":             title,
			"content":           content,
			"tags":              tags,
			"evidence":          []any{evidence},
			"confidence":        experienceExportConfidence,
			"verified":          false,
			"source_experiment": experiment,
		}
		if project != "" {
			record["project"] = project
		}
		if created != "" {
			record["created_at"] = created
		}
		records = append(records, record)
	}

	// a) Ordinary unlinked UTF-8 .md/.txt notes in workspace/experience/.
	dir := filepath.Join(state, "workspace", "experience")
	if entries, err := os.ReadDir(dir); err == nil {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			switch strings.ToLower(filepath.Ext(entry.Name())) {
			case ".md", ".txt":
				names = append(names, entry.Name())
			}
		}
		sort.Strings(names)
		count := 0
		for _, name := range names {
			raw, err := experienceReadFile(filepath.Join(dir, name), experienceReadLimit)
			if err != nil {
				continue
			}
			if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
				continue
			}
			text := strings.TrimSpace(string(raw))
			if text == "" || seenContent[text] {
				continue
			}
			sum := sha256.Sum256(raw)
			count++
			appendNote(
				fmt.Sprintf("hb-%s-workspace-%02d", experiment, count),
				[]any{"workspace-experience"},
				experienceLimitRunes(clean(experienceFirstLine(text)), experienceTitleLimit),
				experienceLimitRunes(clean(text), experienceContentLimit),
				Object{"experiment": experiment, "record": 0, "hash": "sha256:" + hex.EncodeToString(sum[:])},
				"",
			)
		}
	}

	// b) Latest non-stock researcher guide.
	if ref := events.researcher; ref != nil && ref.version != "" && ref.version != "r0" && researcherName.MatchString(ref.version) {
		path := filepath.Join(state, "researcher", "versions", ref.version, "GUIDE.md")
		if raw, err := experienceReadFile(path, experienceReadLimit); err == nil {
			if text := experienceHarvestText(raw); text != "" {
				appendNote(
					fmt.Sprintf("hb-%s-researcher-%s", experiment, ref.version),
					[]any{"researcher-guide", ref.version},
					experienceLimitRunes(clean(experienceFirstLine(text)), experienceTitleLimit),
					experienceLimitRunes(clean(text), experienceContentLimit),
					Object{"experiment": experiment, "record": ref.seq, "hash": experienceEvidenceHash(ref.hash)},
					ref.created,
				)
			}
		}
	}

	// c) Latest delivered harness manifest (skipping the stock v0 harness).
	ref := events.designated
	if ref == nil || ref.version == "" {
		ref = events.fallback
	}
	if ref != nil && ref.version != "" && ref.version != "v0" && versionName.MatchString(ref.version) {
		path := filepath.Join(state, "harness", "versions", ref.version, "MANIFEST.md")
		if raw, err := experienceReadFile(path, experienceReadLimit); err == nil {
			if text := experienceHarvestText(raw); text != "" {
				created := ref.created
				if created == "" {
					created = events.harnessMeta[ref.version]
				}
				appendNote(
					fmt.Sprintf("hb-%s-delivered-%s", experiment, ref.version),
					[]any{"delivered-manifest", ref.version},
					experienceLimitRunes(clean(experienceFirstLine(text)), experienceTitleLimit),
					experienceLimitRunes(clean(text), experienceContentLimit),
					Object{"experiment": experiment, "record": ref.seq, "hash": experienceEvidenceHash(ref.hash)},
					created,
				)
			}
		}
	}
	return records, nil
}

func experienceHarvestText(raw []byte) string {
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func experienceEvidenceHash(hash string) string {
	hash = strings.TrimSpace(hash)
	if strings.HasPrefix(hash, "sha256:") {
		return hash
	}
	return "sha256:" + hash
}

func readExperienceDeliveredLedger(state string) (experienceDeliveredLedger, error) {
	events := experienceDeliveredLedger{harnessMeta: map[string]string{}}
	_, err := ledger.Read(filepath.Join(state, "ledger"), func(e ledger.Record) error {
		value, err := identity.Decode(e.Data)
		if err != nil {
			return nil
		}
		data, ok := value.(Object)
		if !ok {
			return nil
		}
		version, _ := data["version"].(string)
		created, _ := data["created"].(string)
		ref := &experienceDeliveredLedgerRef{version: version, seq: e.Seq, hash: e.Hash, created: created}
		switch e.Kind {
		case "researcher_saved":
			if version != "" {
				events.researcher = ref
			}
		case "delivery_designated":
			if version != "" {
				events.designated = ref
			}
		case "delivery_fallback":
			if version != "" {
				events.fallback = ref
			}
		case "harness_saved":
			if version != "" && created != "" {
				events.harnessMeta[version] = created
			}
		}
		return nil
	})
	if errors.Is(err, ledger.ErrMissing) {
		return events, nil
	}
	if err != nil {
		return experienceDeliveredLedger{}, err
	}
	return events, nil
}

// experienceTaskIDs collects the experiment's own task identifiers from the
// frozen scenario, split lock and practice task directories. Only ids of at
// least four characters are collected to avoid replacing trivial substrings.
func experienceTaskIDs(state string) []string {
	seen := map[string]bool{}
	add := func(id string) {
		id = strings.TrimSpace(id)
		if len(id) < 4 || seen[id] {
			return
		}
		seen[id] = true
	}
	addIDs := func(raw any) {
		switch list := raw.(type) {
		case []any:
			for _, item := range list {
				if id, ok := item.(string); ok {
					add(id)
				}
			}
		case []string:
			for _, id := range list {
				add(id)
			}
		}
	}
	if raw, err := experienceReadFile(filepath.Join(state, "frozen", "scenario", "scenario.json"), experienceReadLimit); err == nil {
		value, err := identity.Decode(raw)
		if cfg, ok := value.(Object); err == nil && ok {
			if tasks, ok := cfg["tasks"].([]any); ok {
				for _, item := range tasks {
					if task, ok := item.(Object); ok {
						if id, ok := task["id"].(string); ok {
							add(id)
						}
					}
				}
			}
		}
	}
	if raw, err := experienceReadFile(filepath.Join(state, "split.lock.json"), experienceReadLimit); err == nil {
		value, err := identity.Decode(raw)
		if lock, ok := value.(Object); err == nil && ok {
			addIDs(lock["practice"])
			addIDs(lock["exam"])
			if split, ok := lock["split"].(Object); ok {
				addIDs(split["practice"])
				addIDs(split["exam"])
			}
		}
	}
	if entries, err := os.ReadDir(filepath.Join(state, "frozen", "practice")); err == nil {
		for _, entry := range entries {
			add(entry.Name())
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if len(ids[i]) != len(ids[j]) {
			return len(ids[i]) > len(ids[j])
		}
		return ids[i] < ids[j]
	})
	return ids
}

func experienceReplaceTaskIDs(text string, ids []string) string {
	for _, id := range ids {
		text = strings.ReplaceAll(text, id, "<task>")
	}
	return text
}
