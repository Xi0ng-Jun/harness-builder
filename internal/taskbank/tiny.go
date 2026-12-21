package taskbank

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

//go:embed tiny_example
var tinyExampleFS embed.FS

// CreateTinyExample writes a minimal, Docker-free, Python-free native paired
// format-2 example project into dir. It never overwrites existing files.
//
// After preparing a local site (`hb-host prepare --local --apply`), the
// example passes `connect` (`hb-host --json connect --agent portable` followed
// by `connect --apply`) and `plan --test` using the built-in Go portable
// runtime and weighted-strings-v1 scorer.
func CreateTinyExample(dir string) error {
	if dir == "" {
		return errors.New("choose a destination directory")
	}
	dest, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	info, err := os.Lstat(dest)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("%s: exists and is not a directory", dest)
		}
		entries, err := os.ReadDir(dest)
		if err != nil {
			return err
		}
		if len(entries) > 0 {
			return fmt.Errorf("%s: directory is not empty", dest)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err = os.Mkdir(dest, 0700); err != nil {
			return err
		}
	} else {
		return err
	}
	sub, err := fs.Sub(tinyExampleFS, "tiny_example")
	if err != nil {
		return err
	}
	return fs.WalkDir(sub, ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil || rel == "." {
			return err
		}
		target := filepath.Join(dest, filepath.FromSlash(rel))
		if d.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		raw, err := fs.ReadFile(sub, rel)
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0600)
	})
}
