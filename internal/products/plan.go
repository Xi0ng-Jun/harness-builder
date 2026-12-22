package products

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// Plan is everything a launcher does: the folders and files it prepares and
// the program it then becomes. Plans are computed without side effects.
type Plan struct {
	Argv  []string // Argv[0] is the absolute program path
	Env   []string // complete environment, sorted
	Stdin string   // file placed on fd 0 before exec; "" keeps the current stdin
	Dirs  []string // created (with parents) before files are written
	Files []File   // written before exec, replacing earlier content
	Trees []Tree   // copied before exec
}

// File is a file a plan writes.
type File struct {
	Path string
	Data []byte
	Mode os.FileMode
}

// Tree copies the regular files and folders of From into To, merging with
// what To already holds. Links and special files are refused.
type Tree struct {
	From, To string
}

// Prepare creates the plan's folders, copies its trees and writes its files.
func (p Plan) Prepare() error {
	for _, dir := range p.Dirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	for _, t := range p.Trees {
		if err := copyTree(t.From, t.To); err != nil {
			return err
		}
	}
	for _, f := range p.Files {
		if err := writeFile(f.Path, f.Data, f.Mode); err != nil {
			return err
		}
	}
	return nil
}

// Exec prepares the plan and replaces the current process with its program.
// It returns only on failure.
func Exec(p Plan) error {
	if len(p.Argv) == 0 {
		return errors.New("empty launch plan")
	}
	if err := p.Prepare(); err != nil {
		return err
	}
	if p.Stdin != "" {
		f, err := os.Open(p.Stdin)
		if err != nil {
			return fmt.Errorf("cannot open the brief: %w", err)
		}
		// Dup3 with no flags leaves fd 0 open across exec.
		if err := syscall.Dup3(int(f.Fd()), 0, 0); err != nil {
			f.Close()
			return err
		}
		f.Close()
	}
	if err := syscall.Exec(p.Argv[0], p.Argv, p.Env); err != nil {
		return fmt.Errorf("cannot start %s: %w", p.Argv[0], err)
	}
	return nil
}

// writeFile replaces path's content without following a link at path.
func writeFile(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// checkTree reports the first link or special file under root.
func checkTree(root string) error {
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.Type()&os.ModeSymlink != 0:
			return errors.New("must not contain symbolic links")
		case !d.IsDir() && !d.Type().IsRegular():
			return errors.New("must contain only regular files and folders")
		}
		return nil
	})
}

func copyTree(from, to string) error {
	if err := checkTree(from); err != nil {
		return fmt.Errorf("%s %w", filepath.Base(from), err)
	}
	return filepath.WalkDir(from, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		target := filepath.Join(to, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			if err := os.Mkdir(target, info.Mode().Perm()|0o700); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			if st, err := os.Lstat(target); err != nil || !st.IsDir() {
				return fmt.Errorf("cannot copy into %s", target)
			}
			return nil
		}
		return copyFile(path, target, info.Mode().Perm())
	})
}

func copyFile(from, to string, mode os.FileMode) error {
	src, err := os.OpenFile(from, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer src.Close()
	if st, err := src.Stat(); err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", from)
	}
	dst, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	if err == nil {
		err = dst.Chmod(mode)
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	return err
}
