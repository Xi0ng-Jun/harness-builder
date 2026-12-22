package project

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"harness-builder/internal/identity"
	"harness-builder/internal/knowledge"
	"harness-builder/internal/worker"
)

func safePath(root, name string, dir, public bool) (string, error) {
	if !filepath.IsLocal(name) || filepath.Clean(name) == "." || slices.Contains(strings.Split(name, "/"), "..") {
		return "", errors.New("expected a project-relative file or folder")
	}
	path := filepath.Join(root, name)
	actual, err := filepath.EvalSymlinks(path)
	if err != nil || actual != path {
		return "", fmt.Errorf("%s: missing or unsafe path", name)
	}
	info, err := os.Lstat(path)
	if err != nil || info.IsDir() != dir {
		return "", fmt.Errorf("wrong file type: %s", name)
	}
	err = filepath.WalkDir(path, func(p string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			return nil
		}
		stat, err := e.Info()
		if err != nil {
			return err
		}
		if !stat.Mode().IsRegular() {
			return fmt.Errorf("not a regular file: %s", p)
		}
		if public {
			base := strings.ToLower(e.Name())
			if stat.Sys().(*syscall.Stat_t).Nlink != 1 || strings.HasPrefix(base, ".env.") || slices.Contains([]string{".env", "site.toml", "credentials.json", "id_rsa", "id_ed25519"}, base) {
				return errors.New("Keep linked files and credential files out of public project inputs.")
			}
		}
		return nil
	})
	return path, err
}

func separate(path string, others []string) error {
	for _, other := range others {
		if path == other || strings.HasPrefix(path, other+"/") || strings.HasPrefix(other, path+"/") {
			return fmt.Errorf("overlapping project inputs: %s and %s", path, other)
		}
	}
	return nil
}

func index(dir string) (map[string]string, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, item := range files {
		id, err := caseID(stem(item.Name()))
		if err != nil {
			return nil, err
		}
		if !item.Type().IsRegular() || out[id] != "" {
			return nil, errors.New("use one regular file per distinct case ID, no subdirectories")
		}
		out[id] = filepath.Join(dir, item.Name())
	}
	return out, nil
}

type Case struct {
	ID, Side, Source, Wrong, Digest, Group string
	input, truth                           stagedFile
}

func (p *Project) checkExposures() error {
	dir := filepath.Join(p.Root, ".hb")
	p.prior = 0
	path := filepath.Join(dir, "exposures.jsonl")
	for _, p := range []string{dir, path} {
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || p == dir && !info.IsDir() || p == path && (!info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1) {
			return errors.New("Use a private, unlinked exposure log")
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	sources, digests, groups := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, line := range bytes.Split(bytes.TrimSuffix(raw, []byte{'\n'}), []byte{'\n'}) {
		if len(raw) == 0 {
			break
		}
		value, err := identity.Decode(line)
		row, _ := value.(Object)
		source, _ := row["source"].(string)
		digest, _ := row["digest"].(string)
		group, hasGroup := row["group"]
		if err != nil || source == "" || digest == "" || !hasGroup || row["time"] == nil || row["plan_id"] == nil {
			return errors.New("Exposure log is incomplete; restore it before continuing")
		}
		if (row["mode"] == "paired") == p.PackageProject() {
			return errors.New("EXAM_EXPOSED: cannot establish independent cases across different input layouts.")
		}
		p.prior++
		sources[source], digests[digest] = true, true
		if group != nil {
			g, ok := group.(string)
			if !ok {
				return errors.New("invalid exposure group")
			}
			groups[g] = true
		}
	}
	for _, item := range p.Cases {
		if sources[item.Source] && item.Group != "" {
			groups[item.Group] = true
		}
	}
	for _, item := range p.Cases {
		if item.Side == "exam" && (sources[item.Source] || digests[item.Digest] || item.Group != "" && groups[item.Group]) {
			return fmt.Errorf("EXAM_EXPOSED: %s or a related case has already been shown to a solver", item.ID)
		}
	}
	return nil
}

func samples(weights worker.Weights, reference []byte, wrong string) error {
	raw, err := os.ReadFile(wrong)
	if err != nil {
		return err
	}
	if weights == nil {
		return checkWrong(reference, raw)
	}
	if _, err = weights.Score(reference, nil); err != nil {
		return err
	}
	v, err := identity.Decode(raw)
	answer, _ := v.(Object)
	invalid := errors.New("WRONG_SAMPLE_REQUIRED: provide a different, valid-format wrong submission for this scorer.")
	if err != nil || len(answer) != len(weights) {
		return invalid
	}
	for k := range weights {
		if _, ok := answer[k].(string); !ok {
			return invalid
		}
	}
	score, err := weights.Score(reference, raw)
	if err != nil || score == "1" {
		return invalid
	}
	return nil
}

func (p *Project) validateFiles() error {
	root := p.Root
	fixed := []string{p.Station.Path}
	for _, name := range []string{".hb", "private", "state", "scenario", "output", "project.toml", "task-check", "site.toml"} {
		fixed = append(fixed, filepath.Join(root, name))
	}
	add := func(name string, dir, public bool) (string, error) {
		path, err := safePath(root, name, dir, public)
		if err != nil {
			return "", err
		}
		if err = separate(path, fixed); err != nil {
			return "", err
		}
		fixed = append(fixed, path)
		return path, nil
	}
	tasks, grade := p.Tasks, p.Evaluation
	inputs, err := add(tasks.Path, tasks.Table == nil, false)
	if err != nil {
		return err
	}
	if p.PackageProject() {
		if p.FileProgram() {
			if _, err = add(p.Agent.Runtime, true, true); err != nil {
				return err
			}
		}
		if _, err = add("grading", true, false); err != nil {
			return err
		}
		if err = p.validatePublic(add, &fixed); err != nil {
			return err
		}
		return p.packageCases(inputs)
	}
	var answers string
	var table *projection
	if tasks.Table != nil {
		if tasks.Table.Reserved != "" {
			if _, err = add(tasks.Table.Reserved, false, false); err != nil {
				return err
			}
		}
		table, err = tasks.Table.read(root, tasks.Path, p.RemoteExam())
		if err != nil {
			return err
		}
		if !slices.Equal(table.practice, tasks.Practice) || !slices.Equal(table.exam, tasks.Exam) {
			return errors.New("SPLIT_REQUIRED: table case IDs or assignments changed; review the mapping.")
		}
	} else {
		if answerName(filepath.Base(inputs)) || reservedName(tasks.PracticeDir) {
			return errors.New("SPLIT_REQUIRED: keep labels and reserved inputs out of practice.")
		}
		answers, err = add(tasks.Labels, true, false)
		if err != nil {
			return err
		}
	}
	rule, err := add(grade.Rule, false, false)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(rule)
	if err != nil {
		return err
	}
	var weights worker.Weights
	if p.pythonScorer() {
		if len(bytes.TrimSpace(raw)) == 0 {
			return errors.New("Provide a nonempty fixed Python scorer.")
		}
	} else {
		weights, err = worker.ParseWeights(raw)
		if err != nil {
			return err
		}
	}
	wrongDir := strings.HasSuffix(grade.Wrong, "/")
	wrong, err := add(grade.Wrong, wrongDir, false)
	if err != nil {
		return err
	}
	var byID map[string]string
	if wrongDir {
		byID, err = index(wrong)
		if err != nil {
			return err
		}
	}
	if p.Agent.Runtime != "@portable" && p.SolverProduct() == "" {
		if _, err := add(p.Agent.Runtime, false, true); err != nil {
			return err
		}
		for _, name := range p.Agent.Files {
			if _, err := add(name, strings.HasSuffix(name, "/"), true); err != nil {
				return err
			}
		}
		if err := p.checkProgram(); err != nil {
			return err
		}
	}
	if err = p.validatePublic(add, &fixed); err != nil {
		return err
	}
	return p.pairedCases(inputs, answers, table, weights, wrong, wrongDir, byID)
}

func (p *Project) validatePublic(add func(string, bool, bool) (string, error), fixed *[]string) error {
	root := p.Root
	for _, name := range p.Agent.Editable {
		if !p.PackageProject() && name == "@task" && (p.Agent.Runtime == "@portable" || p.SolverProduct() != "") {
			continue
		}
		if p.Agent.Product != "" && len(p.Agent.Editable) == 1 && name == "start" {
			continue
		}
		if first := strings.Split(filepath.Clean(name), "/")[0]; first == "start" || first == "MANIFEST.md" {
			return errors.New("Reserved harness path")
		}
		if _, err := add(name, strings.HasSuffix(name, "/"), true); err != nil {
			return err
		}
	}
	for _, name := range p.Materials.Paths {
		path := p.MaterialPath(name)
		if state, version, snapshot := knowledge.Source(path); snapshot {
			if _, err := knowledge.Inspect(state, version); err != nil {
				return err
			}
			if _, err := safePath(filepath.Dir(path), version, true, true); err != nil {
				return err
			}
			for _, restricted := range *fixed {
				if restricted != filepath.Join(root, ".hb") {
					if err := separate(path, []string{restricted}); err != nil {
						return err
					}
				}
			}
			continue
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		path, err = safePath(root, name, info.IsDir(), true)
		if err != nil {
			return err
		}
		if err = separate(path, *fixed); err != nil {
			return err
		}
	}
	return nil
}

func (p *Project) MaterialPath(name string) string {
	if filepath.IsAbs(name) {
		return filepath.Clean(name)
	}
	return filepath.Join(p.Root, name)
}

func (p *Project) pairedCases(inputs, answers string, table *projection, weights worker.Weights, wrong string, wrongDir bool, byID map[string]string) error {
	root, tasks := p.Root, p.Tasks
	var err error
	seen := map[string]bool{}
	ids := map[string]bool{}
	groups := map[string]string{}
	for _, split := range []struct {
		side, name string
		ids        []string
	}{{"practice", tasks.PracticeDir, tasks.Practice}, {"exam", tasks.ExamDir, tasks.Exam}} {
		if (p.trial() || p.RemoteExam()) && split.side == "exam" {
			continue
		}
		var public, private map[string]string
		if table == nil {
			if filepath.Base(split.name) != split.name || !filepath.IsLocal(split.name) || split.name == "." || len(split.ids) == 0 {
				return errors.New("SPLIT_REQUIRED: use distinct practice and exam folders with at least one case each")
			}
			public, err = index(filepath.Join(inputs, split.name))
			if err != nil {
				return err
			}
			private, err = index(filepath.Join(answers, split.name))
			if err != nil {
				return err
			}
			if len(public) != len(split.ids) || len(private) != len(split.ids) {
				return errors.New("input/label ID mismatch")
			}
		}
		for _, id := range split.ids {
			if !identifier.MatchString(id) || ids[id] || table == nil && (public[id] == "" || private[id] == "") {
				return errors.New("duplicate, invalid or missing input/label ID")
			}
			ids[id] = true
			group := tasks.Groups[id]
			if group == "" {
				group = id
			}
			if old := groups[group]; old != "" && old != split.side {
				return errors.New("related tasks must be on one side")
			}
			groups[group] = split.side
			item := Case{ID: id, Side: split.side, Group: tasks.Groups[id]}
			var reference []byte
			if table != nil {
				row := table.rows[id]
				item.Source = tasks.Path + "#" + id
				item.input, item.truth = literal(row.input), literal(row.label)
				reference = []byte(row.label)
			} else {
				item.Source, err = filepath.Rel(root, public[id])
				if err != nil {
					return err
				}
				if _, err = safePath(root, item.Source, false, true); err != nil {
					return err
				}
				item.input.source = public[id]
				item.input.digest, err = identity.File(public[id])
				if err != nil {
					return err
				}
				reference, err = os.ReadFile(private[id])
				if err != nil {
					return err
				}
				item.truth = stagedFile{source: private[id], digest: literal(string(reference)).digest}
			}
			item.Digest = item.input.digest
			if seen[item.Digest] {
				return errors.New("Duplicate input in paired data; resolve related cases before connecting.")
			}
			seen[item.Digest] = true
			incorrect := wrong
			if wrongDir {
				incorrect = byID[id]
				if incorrect == "" {
					return errors.New("WRONG_SAMPLE_REQUIRED: missing case sample")
				}
			}
			if err = samples(weights, reference, incorrect); err != nil {
				return err
			}
			item.Wrong = incorrect
			p.Cases = append(p.Cases, item)
		}
	}
	return p.validateGroups(ids)
}

func (p *Project) validateGroups(ids map[string]bool) error {
	for id, group := range p.Tasks.Groups {
		if !ids[id] || strings.TrimSpace(group) == "" {
			return errors.New("invalid task group")
		}
	}
	return p.checkExposures()
}
