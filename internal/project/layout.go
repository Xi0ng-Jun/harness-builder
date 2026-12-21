package project

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"harness-builder/internal/identity"
	"harness-builder/internal/worker"
)

type stagedFile struct {
	source, content, digest string
}

// TaskLayout keeps source references, not copies of the dataset, during plan
// preview. Samples are independent private trees, never public task inputs.
type TaskLayout struct {
	Tasks  Object `json:"tasks"`
	Checks Object `json:"checks"`
	files  map[string]stagedFile
}

func literal(content string) stagedFile {
	return stagedFile{content: content, digest: fmt.Sprintf("%x", sha256.Sum256([]byte(content)))}
}

func (l *TaskLayout) addTree(root string, files map[string]stagedFile) (string, error) {
	projected := map[string]identity.FileEntry{}
	for target, f := range files {
		l.files[filepath.Join(root, target)] = f
		projected[target] = identity.FileEntry{Digest: f.digest}
	}
	return identity.ProjectedTree(projected)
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
	rule, err := from(filepath.Join(p.Root, p.Evaluation.Rule))
	if err != nil {
		return nil, err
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
	settings := literal(fmt.Sprintf(`{"command": ["@weighted-strings-v1"], "artifact": "%s", "field": ""}`, artifact))
	rulePath := "grading/rule.json"
	if p.pythonScorer() {
		python, err := worker.ProjectPython()
		if err != nil {
			return nil, err
		}
		rulePath = "grading/score.py"
		command := append([]string{"python3", "score.py"}, p.Evaluation.Args...)
		data, err := json.Marshal(Object{"command": command, "artifact": artifact, "field": p.Evaluation.Field, "python": python})
		if err != nil {
			return nil, err
		}
		settings = literal(string(data))
	}
	for _, item := range p.Cases {
		truth, err := from(item.Label)
		if err != nil {
			return nil, err
		}
		wrong, err := from(item.Wrong)
		if err != nil {
			return nil, err
		}
		tests := map[string]stagedFile{rulePath: rule, "case/label": truth, "grading.json": settings}
		task := filepath.Join("tasks", item.ID)
		testHash, err := l.addTree(filepath.Join(task, "tests"), tests)
		if err != nil {
			return nil, err
		}
		verifier, err := identity.Digest(Object{"files": testHash, "config": Object{}, "environment": env, "artifacts": artifacts})
		if err != nil {
			return nil, err
		}
		files := map[string]stagedFile{
			"instruction.md": literal(fmt.Sprintf("Process input.txt for %s and write %s.", item.ID, artifact)),
			"task.toml":      spec, "environment/input.txt": {source: filepath.Join(p.Root, item.Source), digest: item.Digest},
		}
		for name, f := range tests {
			files["tests/"+name] = f
		}
		tree, err := l.addTree(task, files)
		if err != nil {
			return nil, err
		}
		l.Tasks[item.ID] = Object{"tree": tree, "effective": effective, "verifier": verifier}
		scores := p.Evaluation.Scores
		check := Object{"score": scores[0], "wrong_score": scores[1], "empty_score": scores[2]}
		for key, f := range map[string]stagedFile{"reference": truth, "wrong": wrong} {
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
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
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
