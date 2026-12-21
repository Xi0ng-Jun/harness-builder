package taskbank

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
	"harness-builder/internal/identity"
)

func loadCheckSpec(root string) (*checkSpec, error) {
	cleanRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	cfgPath := filepath.Join(cleanRoot, "project.toml")
	info, err := os.Lstat(cfgPath)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("project.toml: expected an unlinked regular file")
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("project.toml: not UTF-8 text")
	}
	var data map[string]any
	if err = toml.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("project.toml: TOML syntax error: %v", err)
	}
	tasks, ok := data["tasks"].(map[string]any)
	if !ok {
		return nil, errors.New("project.toml [tasks]: missing or invalid [tasks] table")
	}
	spec := &checkSpec{
		root:   cleanRoot,
		path:   cfgPath,
		groups: map[string]string{},
		checks: map[string]any{},
	}
	if tasks["table"] != nil {
		spec.mode = "table"
		spec.tableFile, _ = tasks["path"].(string)
	} else if data["mode"] == "paired" {
		spec.mode = "paired"
		spec.tasksPath, _ = tasks["path"].(string)
		spec.labelsPath, _ = tasks["labels"].(string)
		spec.practiceDir, _ = tasks["practice_dir"].(string)
		spec.examDir, _ = tasks["exam_dir"].(string)
	} else {
		spec.mode = "file"
		spec.tasksPath, _ = tasks["path"].(string)
	}
	for _, s := range []struct {
		key  string
		dest *[]string
	}{{"practice", &spec.practice}, {"exam", &spec.exam}} {
		if v, exists := tasks[s.key]; exists {
			list, err := stringList(v)
			if err != nil {
				return nil, fmt.Errorf("project.toml tasks.%s: %w", s.key, err)
			}
			*s.dest = list
		}
	}
	if g, ok := tasks["groups"].(map[string]any); ok {
		for k, v := range g {
			if s, ok := v.(string); ok {
				spec.groups[k] = s
			} else {
				spec.groups[k] = ""
			}
		}
	}
	if eval, ok := data["evaluation"].(map[string]any); ok {
		spec.artifact, _ = eval["artifact"].(string)
		spec.wrong, _ = eval["wrong"].(string)
		if checks, ok := eval["checks"].(map[string]any); ok {
			spec.checks = checks
		}
	}
	if spec.tasksPath == "" && spec.mode != "table" {
		return nil, errors.New("project.toml tasks.path: expected a non-empty folder path")
	}
	return spec, nil
}

func checkFileCases(spec *checkSpec, order []string, sides map[string]string, byID map[string][]string) []taskEntry {
	instrSeen := map[string]map[string][]string{}
	entries := make([]taskEntry, 0, len(order))
	for _, id := range order {
		side := sides[id]
		if !validTaskID(id) || id == defaultsFile {
			continue
		}
		dir := filepath.Join(spec.root, spec.tasksPath, id)
		info, err := os.Lstat(dir)
		if err != nil {
			byID[id] = append(byID[id], fmt.Sprintf("folder %s not found", dir))
			continue
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			byID[id] = append(byID[id], fmt.Sprintf("folder %s: expected an unlinked directory", dir))
			continue
		}
		instrPath := filepath.Join(dir, "instruction.md")
		instrHash := ""
		if st, err := os.Lstat(instrPath); err != nil {
			byID[id] = append(byID[id], fmt.Sprintf("instruction.md: %v", err))
		} else if !st.Mode().IsRegular() {
			byID[id] = append(byID[id], "instruction.md: expected an unlinked regular file")
		} else if raw, err := os.ReadFile(instrPath); err != nil {
			byID[id] = append(byID[id], fmt.Sprintf("instruction.md: %v", err))
		} else if !utf8.Valid(raw) {
			byID[id] = append(byID[id], "instruction.md is not UTF-8 text")
		} else {
			norm := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(string(raw))
			if strings.TrimSpace(norm) == "" {
				byID[id] = append(byID[id], "instruction.md is empty")
			} else {
				if instrSeen[norm] == nil {
					instrSeen[norm] = map[string][]string{}
				}
				instrSeen[norm][side] = append(instrSeen[norm][side], id)
				instrHash = fmt.Sprintf("%x", sha256.Sum256(raw))
			}
		}
		inputDir := filepath.Join(dir, "input")
		inputHash := checkInputDir(inputDir, spec.artifact, id, byID)
		if st, err := os.Lstat(filepath.Join(dir, "private")); err == nil && (!st.IsDir() || st.Mode()&os.ModeSymlink != 0) {
			byID[id] = append(byID[id], "private/: expected an unlinked directory")
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			byID[id] = append(byID[id], fmt.Sprintf("private/: %v", err))
		}
		if sample, ok := spec.checks[id].(map[string]any); ok {
			for _, key := range []string{"reference", "wrong"} {
				rel, _ := sample[key].(string)
				if rel == "" {
					byID[id] = append(byID[id], fmt.Sprintf("evaluation.checks.%s.%s: missing path", id, key))
					continue
				}
				sampleDir := filepath.Join(spec.root, rel)
				if st, err := os.Lstat(sampleDir); err != nil || !st.IsDir() {
					byID[id] = append(byID[id], fmt.Sprintf("evaluation.checks.%s.%s: folder %s not found", id, key, rel))
					continue
				}
				if spec.artifact != "" {
					artPath := filepath.Join(sampleDir, spec.artifact)
					if st, err := os.Lstat(artPath); err != nil || !st.Mode().IsRegular() {
						byID[id] = append(byID[id], fmt.Sprintf("evaluation.checks.%s.%s: missing artifact %s", id, key, spec.artifact))
					}
				}
			}
		}
		digest := ""
		if instrHash != "" && inputHash != "" {
			digest, _ = identity.Digest(map[string]any{"prompt": instrHash, "files": inputHash})
		}
		entries = append(entries, taskEntry{
			id:     id,
			side:   side,
			source: filepath.Join(spec.tasksPath, id),
			digest: digest,
			group:  spec.groups[id],
		})
	}
	for _, sideMap := range instrSeen {
		if len(sideMap) == 2 {
			for side, ids := range sideMap {
				other := "exam"
				if side == "exam" {
					other = "practice"
				}
				msg := fmt.Sprintf("instruction.md is the same as that of %s task %s; a task cannot be on both sides", other, strings.Join(sideMap[other], ", "))
				for _, id := range ids {
					byID[id] = append(byID[id], msg)
				}
			}
		}
	}
	return entries
}

func checkInputDir(dir, artifact, id string, byID map[string][]string) string {
	info, err := os.Lstat(dir)
	if err != nil {
		byID[id] = append(byID[id], fmt.Sprintf("input/: %v", err))
		return ""
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		byID[id] = append(byID[id], "input/: expected an unlinked directory")
		return ""
	}
	list, err := os.ReadDir(dir)
	if err != nil {
		byID[id] = append(byID[id], fmt.Sprintf("input/: %v", err))
		return ""
	}
	for _, entry := range list {
		name := entry.Name()
		if artifact != "" && name == artifact {
			byID[id] = append(byID[id], fmt.Sprintf("input/%s: declared output must not exist in public input", name))
		}
		lower := strings.ToLower(name)
		if lower == "dockerfile" || lower == "docker-compose.yaml" || lower == "docker-compose.yml" {
			byID[id] = append(byID[id], fmt.Sprintf("input/%s: reserved Harbor build file in public inputs", name))
		}
	}
	bad := false
	_ = filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		if err != nil {
			byID[id] = append(byID[id], fmt.Sprintf("input: %v", err))
			bad = true
			return nil
		}
		if e.IsDir() {
			return nil
		}
		st, err := e.Info()
		if err != nil || !st.Mode().IsRegular() {
			byID[id] = append(byID[id], fmt.Sprintf("input: not a regular file: %s", e.Name()))
			bad = true
			return nil
		}
		base := strings.ToLower(e.Name())
		if stat, ok := st.Sys().(*syscall.Stat_t); ok && stat.Nlink != 1 {
			byID[id] = append(byID[id], fmt.Sprintf("input/%s: linked files are not allowed", e.Name()))
			bad = true
		}
		if strings.HasPrefix(base, ".env.") || slices.Contains([]string{".env", "site.toml", "credentials.json", "id_rsa", "id_ed25519"}, base) {
			byID[id] = append(byID[id], fmt.Sprintf("input/%s: credential files are not allowed", e.Name()))
			bad = true
		}
		return nil
	})
	if bad {
		return ""
	}
	sum, err := identity.Tree(dir)
	if err != nil {
		return ""
	}
	return sum
}

func stemName(name string) string {
	ext := filepath.Ext(name)
	if ext == name {
		return name
	}
	return strings.TrimSuffix(name, ext)
}

func indexCaseDir(dir string) (map[string]string, error) {
	items, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, item := range items {
		name := stemName(item.Name())
		id := name
		if !taskIDPattern.MatchString(name) {
			sum := sha256.Sum256([]byte(name))
			id = fmt.Sprintf("case-%x", sum[:8])
		}
		if !item.Type().IsRegular() || out[id] != "" {
			return nil, fmt.Errorf("%s: expected one regular file per distinct case ID", dir)
		}
		out[id] = filepath.Join(dir, item.Name())
	}
	return out, nil
}

func checkPairedCases(spec *checkSpec, order []string, sides map[string]string, byID map[string][]string) []taskEntry {
	dirBySide := map[string]string{"practice": spec.practiceDir, "exam": spec.examDir}
	inIndex := map[string]map[string]string{}
	lblIndex := map[string]map[string]string{}
	sideErr := map[string]string{}
	if spec.practiceDir != "" && spec.practiceDir == spec.examDir {
		sideErr["practice"] = "practice_dir and exam_dir must be distinct"
		sideErr["exam"] = "practice_dir and exam_dir must be distinct"
	}
	for _, side := range []string{"practice", "exam"} {
		sub := dirBySide[side]
		if sub == "" {
			if side == "practice" || len(spec.exam) > 0 {
				sideErr[side] = fmt.Sprintf("tasks.%s_dir: missing", side)
			}
			continue
		}
		pub, err := indexCaseDir(filepath.Join(spec.root, spec.tasksPath, sub))
		if err != nil {
			sideErr[side] = fmt.Sprintf("input folder %s/%s: %v", spec.tasksPath, sub, err)
			continue
		}
		priv, err := indexCaseDir(filepath.Join(spec.root, spec.labelsPath, sub))
		if err != nil {
			sideErr[side] = fmt.Sprintf("label folder %s/%s: %v", spec.labelsPath, sub, err)
			continue
		}
		inIndex[side], lblIndex[side] = pub, priv
	}
	var wrongIndex map[string]string
	wrongDir := strings.HasSuffix(spec.wrong, "/")
	if wrongDir {
		wrongIndex, _ = indexCaseDir(filepath.Join(spec.root, spec.wrong))
	}
	digestSeen := map[string][]string{}
	entries := make([]taskEntry, 0, len(order))
	for _, id := range order {
		side := sides[id]
		if msg := sideErr[side]; msg != "" {
			byID[id] = append(byID[id], msg)
			continue
		}
		pubPath := inIndex[side][id]
		privPath := lblIndex[side][id]
		if pubPath == "" {
			byID[id] = append(byID[id], fmt.Sprintf("missing input file for %s in %s/%s", id, spec.tasksPath, dirBySide[side]))
		}
		if privPath == "" {
			byID[id] = append(byID[id], fmt.Sprintf("missing label file for %s in %s/%s", id, spec.labelsPath, dirBySide[side]))
		}
		if wrongDir && wrongIndex != nil && wrongIndex[id] == "" {
			byID[id] = append(byID[id], fmt.Sprintf("missing wrong sample file for %s in %s", id, spec.wrong))
		} else if !wrongDir && spec.wrong != "" {
			if st, err := os.Lstat(filepath.Join(spec.root, spec.wrong)); err != nil || !st.Mode().IsRegular() {
				byID[id] = append(byID[id], fmt.Sprintf("wrong sample %s: missing or not a regular file", spec.wrong))
			}
		}
		digest := ""
		src := ""
		if pubPath != "" {
			src, _ = filepath.Rel(spec.root, pubPath)
			if sum, err := identity.File(pubPath); err == nil {
				digest = sum
				digestSeen[digest] = append(digestSeen[digest], id)
			}
		}
		entries = append(entries, taskEntry{id: id, side: side, source: src, digest: digest, group: spec.groups[id]})
	}
	for _, ids := range digestSeen {
		if len(ids) > 1 {
			msg := fmt.Sprintf("duplicate input content shared by %s", strings.Join(ids, ", "))
			for _, id := range ids {
				byID[id] = append(byID[id], msg)
			}
		}
	}
	return entries
}

func checkTableCases(spec *checkSpec, order []string, sides map[string]string, byID map[string][]string) ([]taskEntry, []string) {
	var global []string
	if spec.tableFile == "" {
		global = append(global, "tasks.path: missing table file path")
	} else if st, err := os.Lstat(filepath.Join(spec.root, spec.tableFile)); err != nil || !st.Mode().IsRegular() {
		global = append(global, fmt.Sprintf("tasks.path %s: missing or not a regular file", spec.tableFile))
	}
	entries := make([]taskEntry, 0, len(order))
	for _, id := range order {
		entries = append(entries, taskEntry{
			id:     id,
			side:   sides[id],
			source: spec.tableFile + "#" + id,
			group:  spec.groups[id],
		})
	}
	return entries, global
}

func checkExposureLog(spec *checkSpec, entries []taskEntry) map[string][]string {
	out := map[string][]string{}
	dir := filepath.Join(spec.root, ".hb")
	logPath := filepath.Join(dir, "exposures.jsonl")
	for _, p := range []string{dir, logPath} {
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			return out
		}
		if err != nil || (p == dir && !info.IsDir()) || (p == logPath && (!info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1)) {
			out[""] = append(out[""], "exposure log: expected a private, unlinked regular file")
			return out
		}
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		out[""] = append(out[""], fmt.Sprintf("exposure log: %v", err))
		return out
	}
	if len(raw) == 0 {
		return out
	}
	sources, digests, groups := map[string]bool{}, map[string]bool{}, map[string]bool{}
	isFile := spec.mode == "file"
	for _, line := range bytes.Split(bytes.TrimSuffix(raw, []byte{'\n'}), []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		value, err := identity.Decode(line)
		row, _ := value.(map[string]any)
		source, _ := row["source"].(string)
		digest, _ := row["digest"].(string)
		group, hasGroup := row["group"]
		if err != nil || source == "" || digest == "" || !hasGroup || row["time"] == nil || row["plan_id"] == nil {
			out[""] = append(out[""], "exposure log is incomplete; restore it before continuing")
			return out
		}
		if (row["mode"] == "paired") == isFile {
			out[""] = append(out[""], "EXAM_EXPOSED: cannot establish independent cases across different input layouts")
			return out
		}
		sources[source], digests[digest] = true, true
		if group != nil {
			g, ok := group.(string)
			if !ok {
				out[""] = append(out[""], "exposure log: invalid exposure group")
				return out
			}
			groups[g] = true
		}
	}
	for _, e := range entries {
		if sources[e.source] && e.group != "" {
			groups[e.group] = true
		}
	}
	for _, e := range entries {
		if e.side == "exam" && (sources[e.source] || (e.digest != "" && digests[e.digest]) || (e.group != "" && groups[e.group])) {
			out[e.id] = append(out[e.id], fmt.Sprintf("EXAM_EXPOSED: %s or a related case has already been shown to a solver", e.id))
		}
	}
	return out
}
