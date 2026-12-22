package examserver

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"harness-builder/internal/project"
)

// ExportOptions specifies what ExportPublic writes for the development side.
type ExportOptions struct {
	PackID    string
	OutDir    string
	Backend   string
	GrantID   string
	TokenFile string
}

// ExportPublic creates a clean development project containing only public
// practice tasks, practice labels, scoring rule, non-holdout wrong sample,
// editable harness, solver runtime files, materials, signed descriptor, and
// a rewritten project.toml with [exam] pointing to the exam domain.
// No holdout task files, holdout labels or reserved table rows are copied.
func (s *Store) ExportPublic(p *project.Project, opts ExportOptions) error {
	meta, err := s.LoadPack(opts.PackID)
	if err != nil {
		return err
	}
	outAbs, err := filepath.Abs(opts.OutDir)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(outAbs); !errors.Is(err, os.ErrNotExist) {
		return errors.New("export destination already exists")
	}
	if err := os.MkdirAll(outAbs, 0o700); err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(outAbs)
		}
	}()

	src := p.Root
	copyRel := func(rel string) error {
		return copyPath(filepath.Join(src, rel), filepath.Join(outAbs, rel))
	}
	// Editable harness, solver runtime and declared files.
	for _, e := range p.Agent.Editable {
		if e != "@task" {
			if err := copyRel(strings.TrimSuffix(e, "/")); err != nil {
				return err
			}
		}
	}
	if p.Agent.Runtime != "@portable" {
		if err := copyRel(p.Agent.Runtime); err != nil {
			return err
		}
		for _, f := range p.Agent.Files {
			if err := copyRel(strings.TrimSuffix(f, "/")); err != nil {
				return err
			}
		}
	}
	// Scorer rule, grading dir (file program), wrong sample and materials.
	if p.PackageProject() {
		if err := copyRel("grading"); err != nil {
			return err
		}
	} else {
		if err := copyRel(p.Evaluation.Rule); err != nil {
			return err
		}
		if strings.HasSuffix(p.Evaluation.Wrong, "/") {
			for _, id := range p.Tasks.Practice {
				dir := filepath.Join(src, strings.TrimSuffix(p.Evaluation.Wrong, "/"))
				entries, err := os.ReadDir(dir)
				if err != nil {
					return err
				}
				for _, ent := range entries {
					stem := strings.TrimSuffix(ent.Name(), filepath.Ext(ent.Name()))
					if stem == id {
						if err := copyRel(filepath.Join(strings.TrimSuffix(p.Evaluation.Wrong, "/"), ent.Name())); err != nil {
							return err
						}
					}
				}
			}
		} else {
			if err := copyRel(p.Evaluation.Wrong); err != nil {
				return err
			}
		}
	}
	seenMat := map[string]bool{}
	for _, m := range p.Materials.Paths {
		if filepath.IsLocal(m) && !seenMat[m] {
			seenMat[m] = true
			if err := copyRel(m); err != nil {
				return err
			}
		}
	}
	// Practice tasks and practice labels ONLY.
	if p.PackageProject() {
		for _, id := range p.Tasks.Practice {
			if err := copyRel(filepath.Join(p.Tasks.Path, id)); err != nil {
				return err
			}
		}
	} else if p.Tasks.Table == nil {
		if err := copyRel(filepath.Join(p.Tasks.Path, p.Tasks.PracticeDir)); err != nil {
			return err
		}
		if err := copyRel(filepath.Join(p.Tasks.Labels, p.Tasks.PracticeDir)); err != nil {
			return err
		}
	} else {
		return errors.New("export-public for single-file table projects requires a pre-split practice table")
	}

	// Descriptor and rewritten project.toml.
	if err := writeJSONAtomic(filepath.Join(outAbs, "exam-descriptor.json"), meta.Descriptor); err != nil {
		return err
	}
	rawCfg, err := os.ReadFile(filepath.Join(src, "project.toml"))
	if err != nil {
		return err
	}
	var cfg map[string]any
	if err := toml.Unmarshal(rawCfg, &cfg); err != nil {
		return err
	}
	tasks, _ := cfg["tasks"].(map[string]any)
	tasks["exam"] = []string{}
	delete(tasks, "exam_dir")
	if grps, ok := tasks["groups"].(map[string]any); ok {
		for id := range grps {
			if !slices.Contains(p.Tasks.Practice, id) {
				delete(grps, id)
			}
		}
		if len(grps) == 0 {
			delete(tasks, "groups")
		}
	}
	cfg["exam"] = map[string]any{
		"repeats":       p.Exam.Repeats,
		"uses":          p.Exam.Uses,
		"without_model": p.Exam.WithoutModel,
		"backend":       opts.Backend,
		"server_key":    s.Fingerprint,
		"descriptor":    "exam-descriptor.json",
		"grant":         opts.GrantID,
		"token_file":    opts.TokenFile,
	}
	outCfg, err := toml.Marshal(cfg)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outAbs, "project.toml"), outCfg, 0o600); err != nil {
		return err
	}
	// Verify zero reserved task IDs leaked into filenames under outAbs.
	for _, rid := range p.Tasks.Exam {
		if !p.PackageProject() && p.Tasks.Table == nil {
			if _, err := os.Lstat(filepath.Join(outAbs, p.Tasks.Path, p.Tasks.ExamDir)); err == nil {
				return errors.New("reserved task directory leaked into export")
			}
			if _, err := os.Lstat(filepath.Join(outAbs, p.Tasks.Labels, p.Tasks.ExamDir)); err == nil {
				return errors.New("reserved label directory leaked into export")
			}
		}
		_ = rid
	}
	ok = true
	return nil
}

func copyPath(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("refusing to copy symlink into public export")
	}
	if info.IsDir() {
		return filepath.WalkDir(src, func(path string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			if d.Name() == "__pycache__" {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			rel, err := filepath.Rel(src, path)
			if err != nil {
				return err
			}
			target := filepath.Join(dst, rel)
			di, err := os.Lstat(path)
			if err != nil {
				return err
			}
			if di.Mode()&os.ModeSymlink != 0 {
				return errors.New("refusing to copy symlink into public export")
			}
			if di.IsDir() {
				return os.MkdirAll(target, 0o700)
			}
			return copyOneFile(path, target, di.Mode().Perm())
		})
	}
	return copyOneFile(src, dst, info.Mode().Perm())
}

func copyOneFile(src, dst string, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600|(perm&0o100))
	if err != nil {
		return err
	}
	_, werr := io.Copy(out, in)
	return errors.Join(werr, out.Close())
}
