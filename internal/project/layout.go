package project

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"harness-builder/internal/identity"
	"harness-builder/internal/worker"
)

type stagedFile struct {
	source, content, digest string
	executable              bool
}

// Retain file references or selected table cells, never whole table records.
// Samples are independent private trees, never public task inputs.
type TaskLayout struct {
	Tasks  Object `json:"tasks"`
	Checks Object `json:"checks"`
	files  map[string]stagedFile
	dirs   []string
}

func literal(content string) stagedFile {
	return stagedFile{content: content, digest: fmt.Sprintf("%x", sha256.Sum256([]byte(content)))}
}

func (l *TaskLayout) addTree(root string, files map[string]stagedFile, dirs ...string) (string, error) {
	projected := map[string]identity.FileEntry{}
	for _, dir := range dirs {
		l.dirs = append(l.dirs, filepath.Join(root, dir))
	}
	for target, f := range files {
		l.files[filepath.Join(root, target)] = f
		projected[target] = identity.FileEntry{Digest: f.digest, Executable: f.executable}
	}
	return identity.ProjectedLayout(projected, dirs)
}

func projectDir(src, target string, files map[string]stagedFile, dirs *[]string) error {
	return filepath.WalkDir(src, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if path != src && (name == ".git" || name == "__pycache__" || strings.HasSuffix(name, ".pyc") || strings.HasSuffix(name, ".pyo")) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		dst := filepath.Join(target, rel)
		if entry.IsDir() {
			*dirs = append(*dirs, dst)
			return nil
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return errors.New("expected unlinked regular task file")
		}
		digest, err := identity.File(path)
		if err != nil {
			return err
		}
		files[dst] = stagedFile{source: path, digest: digest, executable: info.Mode()&0111 != 0}
		return nil
	})
}

func (p *Project) Layout() (*TaskLayout, error) {
	l := &TaskLayout{Tasks: Object{}, Checks: Object{}, files: map[string]stagedFile{}}
	hashes := map[string]string{}
	from := func(path string) (stagedFile, error) {
		if hashes[path] == "" {
			digest, err := identity.File(path)
			if err != nil {
				return stagedFile{}, err
			}
			hashes[path] = digest
		}
		return stagedFile{source: path, digest: hashes[path]}, nil
	}
	artifact := p.Evaluation.Artifact
	env := Object{"workdir": "/work", "hb_native": true}
	artifacts := []any{"/work/" + artifact}
	effective, err := identity.Digest(Object{"schema_version": "1.4", "artifacts": artifacts, "environment": env})
	if err != nil {
		return nil, err
	}
	// Match the generated schema's exact bytes as well as its parsed meaning.
	// Both interpolated identifiers were restricted to ASCII file names at intake.
	spec := literal(fmt.Sprintf("schema_version = \"1.4\"\nartifacts = [\"/work/%s\"]\n\n[environment]\nworkdir = \"/work\"\nhb_native = true\n", artifact))
	common := map[string]stagedFile{}
	var commonDirs []string
	var settings Object
	if p.PackageProject() {
		if err = projectDir(filepath.Join(p.Root, "grading"), "grading", common, &commonDirs); err != nil {
			return nil, err
		}
		settings = Object{"command": p.Evaluation.Command, "artifact": artifact}
		if p.Evaluation.Command[0] == "python3" {
			settings["python"] = p.Interpreter
		}
	} else {
		rule, err := from(filepath.Join(p.Root, p.Evaluation.Rule))
		if err != nil {
			return nil, err
		}
		if p.pythonScorer() {
			python, err := worker.ProjectPython()
			if err != nil {
				return nil, err
			}
			common["grading/score.py"] = rule
			command := append([]string{"python3", "score.py"}, p.Evaluation.Args...)
			settings = Object{"command": command, "artifact": artifact, "field": p.Evaluation.Field, "python": python}
		} else {
			common["grading/rule.json"] = rule
			common["grading.json"] = literal(fmt.Sprintf(`{"command": ["@weighted-strings-v1"], "artifact": "%s", "field": ""}`, artifact))
		}
	}
	if settings != nil {
		data, err := json.Marshal(settings)
		if err != nil {
			return nil, err
		}
		common["grading.json"] = literal(string(data))
	}
	for _, item := range p.Cases {
		tests := maps.Clone(common)
		testDirs := append([]string{}, commonDirs...)
		files := map[string]stagedFile{"task.toml": spec}
		var dirs []string
		if p.PackageProject() {
			base := filepath.Join(p.Root, item.Source)
			files["instruction.md"] = item.input
			if err = projectDir(filepath.Join(base, "input"), "environment", files, &dirs); err != nil {
				return nil, err
			}
			private := filepath.Join(base, "private")
			if _, err = os.Lstat(private); errors.Is(err, os.ErrNotExist) {
				testDirs = append(testDirs, "case")
			} else if err != nil {
				return nil, err
			} else if err = projectDir(private, "case", tests, &testDirs); err != nil {
				return nil, err
			}
		} else {
			files["instruction.md"] = literal(fmt.Sprintf("Process input.txt for %s and write %s.", item.ID, artifact))
			files["environment/input.txt"] = item.input
			tests["case/label"] = item.truth
		}
		task := filepath.Join("tasks", item.ID)
		testHash, err := l.addTree(filepath.Join(task, "tests"), tests, testDirs...)
		if err != nil {
			return nil, err
		}
		verifier, err := identity.Digest(Object{"files": testHash, "config": Object{}, "environment": env, "artifacts": artifacts})
		if err != nil {
			return nil, err
		}
		for _, dir := range testDirs {
			dirs = append(dirs, "tests/"+dir)
		}
		for name, f := range tests {
			files["tests/"+name] = f
		}
		tree, err := l.addTree(task, files, dirs...)
		if err != nil {
			return nil, err
		}
		manifest := Object{"tree": tree, "effective": effective, "verifier": verifier}
		if p.PackageProject() {
			// The staged prompt normalizes newlines and the input omits caches.
			// Preserve the original identity for renamed cases in later trials.
			manifest["source_digest"] = item.Digest
		}
		l.Tasks[item.ID] = manifest
		var check Object
		samples := map[string]stagedFile{}
		if p.PackageProject() {
			sample, ok := p.Evaluation.Checks[item.ID].(Object)
			if !ok {
				continue
			}
			check = maps.Clone(sample)
			for _, key := range []string{"reference", "wrong"} {
				samples[key], err = from(filepath.Join(p.Root, sample[key].(string), artifact))
				if err != nil {
					return nil, err
				}
			}
		} else {
			scores := p.Evaluation.Scores
			check = Object{"score": scores[0], "wrong_score": scores[1], "empty_score": scores[2]}
			samples["reference"] = item.truth
			samples["wrong"], err = from(item.Wrong)
			if err != nil {
				return nil, err
			}
		}
		for key, f := range samples {
			check[key], err = l.addTree(filepath.Join("private", item.ID, key), map[string]stagedFile{"artifacts/work/" + artifact: f})
			if err != nil {
				return nil, err
			}
		}
		l.Checks[item.ID] = check
	}
	return l, nil
}

func (f stagedFile) copy(path string) error {
	var src io.Reader = strings.NewReader(f.content)
	if f.source != "" {
		actual, err := filepath.EvalSymlinks(f.source)
		if err != nil || actual != f.source {
			return errors.New("unexpected linked staging source")
		}
		file, err := os.OpenFile(f.source, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return errors.New("staging source must be a regular file")
		}
		src = file
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	mode := os.FileMode(0600)
	if f.executable {
		mode = 0700
	}
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(h, out), src)
	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != f.digest {
		return errors.New("source changed during staging; review the new plan")
	}
	return nil
}

// Stage creates an unpublished working tree below a caller-owned private
// directory. A failed copy never returns a usable partial snapshot.
func (l *TaskLayout) Stage(parent string) (string, error) {
	dest, err := os.MkdirTemp(parent, "hb-tasks-")
	if err != nil {
		return "", err
	}
	for _, dir := range l.dirs {
		if err = os.MkdirAll(filepath.Join(dest, dir), 0700); err != nil {
			return "", errors.Join(err, os.RemoveAll(dest))
		}
	}
	for name, f := range l.files {
		if err = f.copy(filepath.Join(dest, name)); err != nil {
			return "", errors.Join(err, os.RemoveAll(dest))
		}
	}
	return dest, nil
}

// CheckLayout verifies a staged project against a previously approved manifest.
func (l *TaskLayout) CheckLayout(tasks, checks Object) error {
	a, err := identity.Canonical(Object{"tasks": l.Tasks, "checks": l.Checks})
	if err != nil {
		return err
	}
	b, err := identity.Canonical(Object{"tasks": tasks, "checks": checks})
	if err != nil {
		return err
	}
	if !bytes.Equal(a, b) {
		return errors.New("generated tasks or samples differ from the preview")
	}
	return nil
}

// LayoutControl is the distribution's transitional adapter. Return identities
// only; neither labels nor reference samples are included in preview output.
func LayoutControl(in io.Reader, out io.Writer) error {
	raw, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	v, err := identity.Decode(raw)
	if err != nil {
		return err
	}
	request, _ := v.(Object)
	given, _ := request["site"].(string)
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	p, err := load(root, given, false)
	if err != nil {
		return err
	}
	if p == nil || p.Deadline != 0 {
		_, err = io.WriteString(out, "null\n")
		return err
	}
	layout, err := p.Layout()
	if err != nil {
		return err
	}
	result := Object{"tasks": layout.Tasks, "checks": layout.Checks}
	if parent, ok := request["parent"]; ok {
		path, ok := parent.(string)
		if !ok || !filepath.IsAbs(path) {
			return errors.New("expected private staging directory")
		}
		actual, err := filepath.EvalSymlinks(path)
		if err != nil || actual != path {
			return errors.New("unexpected staging path")
		}
		tasks, _ := request["tasks"].(Object)
		checks, _ := request["checks"].(Object)
		if err = layout.CheckLayout(tasks, checks); err != nil {
			return err
		}
		dest, err := layout.Stage(path)
		if err != nil {
			return err
		}
		result = Object{"directory": dest}
	}
	data, err := identity.Canonical(result)
	if err != nil {
		return err
	}
	_, err = out.Write(data)
	return err
}
