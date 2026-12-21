package plan

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
	"harness-builder/internal/project"
	"harness-builder/internal/worker"
)

// The plan and staging code use the same map, including the original modes.
type projection struct {
	sources   map[string]string
	generated map[string]string
	dirs      []string
	hash      string
}

func projectFiles(p *project.Project, runtime bool) (*projection, error) {
	x := &projection{sources: map[string]string{}, generated: map[string]string{}}
	files := map[string]identity.FileEntry{}
	paths := p.Agent.Editable
	if runtime {
		paths = append([]string{p.Agent.Runtime}, p.Agent.Files...)
	} else {
		names := p.Program()["editable"].([]string)
		x.generated["MANIFEST.md"] = Manifest(strings.Join(names, ", "))
		if !p.FileProgram() && p.Agent.Runtime == "@portable" && paths[0] == "@task" {
			x.generated["task.md"] = TaskPrompt
			paths = nil
		}
	}
	for name, text := range x.generated {
		files[name] = identity.FileEntry{Digest: textHash(text)}
	}
	for _, name := range paths {
		target := filepath.Clean(name)
		if runtime {
			if p.FileProgram() {
				target = "."
			} else if name == p.Agent.Runtime {
				target = "program.py"
			} else {
				var err error
				target, err = filepath.Rel(filepath.Dir(p.Agent.Runtime), name)
				if err != nil {
					return nil, err
				}
			}
		}
		src := filepath.Join(p.Root, name)
		err := filepath.WalkDir(src, func(path string, e os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(src, path)
			if err != nil {
				return err
			}
			dst := filepath.Join(target, rel)
			if slices.ContainsFunc(strings.Split(dst, "/"), func(s string) bool {
				return s == "__pycache__" || s == ".git" || strings.HasSuffix(s, ".pyc") || strings.HasSuffix(s, ".pyo")
			}) {
				if path == src {
					return errors.New("reserved program input")
				}
				if e.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if e.IsDir() {
				if dst != "." {
					x.dirs = append(x.dirs, dst)
				}
				return nil
			}
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
				return errors.New("expected unlinked program input")
			}
			digest, err := identity.File(path)
			if err != nil {
				return err
			}
			files[dst] = identity.FileEntry{Digest: digest, Executable: info.Mode()&0111 != 0}
			x.sources[dst] = path
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	var err error
	x.hash, err = identity.ProjectedLayout(files, x.dirs)
	return x, err
}

func (x *projection) stage(dir string) error {
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	for _, d := range x.dirs {
		if err := os.MkdirAll(filepath.Join(dir, d), 0700); err != nil {
			return err
		}
	}
	for name, src := range x.sources {
		if err := copyFile(src, filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	for name, text := range x.generated {
		if err := configfile.Create(filepath.Join(dir, name), []byte(text)); err != nil {
			return err
		}
	}
	return matchTree(dir, x.hash)
}

func (p *Plan) EditableTree() map[string]bool {
	entries := map[string]bool{}
	add := func(name string, dir bool) {
		entries[name] = dir
		for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
			entries[parent] = true
		}
	}
	for name := range p.editable.sources {
		add(name, false)
	}
	for name := range p.editable.generated {
		add(name, false)
	}
	for _, name := range p.editable.dirs {
		add(name, true)
	}
	return entries
}

func (p *Plan) pairedProgram() worker.PairedProgram {
	a := p.Project.Agent
	return worker.PairedProgram{Python: p.Project.Interpreter, Tree: p.runtime.hash, Args: p.Project.ProgramArgs(), Prompt: filepath.Clean(a.Editable[0]), Env: a.Env}
}
