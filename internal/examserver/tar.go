package examserver

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"harness-builder/internal/identity"
)

// MaxArchiveBytes bounds a single uploaded harness object archive.
const MaxArchiveBytes = 64 << 20

// PackTree encodes dir into a deterministic tar archive containing only
// regular files and directories. Symlinks and special files are rejected.
func PackTree(dir string) ([]byte, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil || real != filepath.Clean(dir) {
		return nil, errors.New("object directory unavailable or linked")
	}
	var names []string
	err = filepath.WalkDir(real, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if path == real {
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return errors.New("object tree contains a symlink or special file")
		}
		rel, err := filepath.Rel(real, path)
		if err != nil || !filepath.IsLocal(rel) {
			return errors.New("invalid path in object tree")
		}
		names = append(names, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(names)

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, rel := range names {
		full := filepath.Join(real, filepath.FromSlash(rel))
		info, err := os.Lstat(full)
		if err != nil {
			return nil, err
		}
		hdr := &tar.Header{Name: rel, Mode: int64(info.Mode().Perm() & 0o700)}
		if info.IsDir() {
			hdr.Typeflag = tar.TypeDir
			hdr.Name += "/"
			hdr.Mode = 0o700
		} else {
			hdr.Typeflag = tar.TypeReg
			hdr.Size = info.Size()
			hdr.Mode = int64(0o600 | (info.Mode().Perm() & 0o100))
		}
		if buf.Len()+int(hdr.Size) > MaxArchiveBytes {
			return nil, errors.New("object archive exceeds size limit")
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if info.IsDir() {
			continue
		}
		f, err := os.Open(full)
		if err != nil {
			return nil, err
		}
		_, err = io.Copy(tw, io.LimitReader(f, hdr.Size+1))
		cerr := f.Close()
		if err != nil || cerr != nil {
			return nil, errors.Join(err, cerr)
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// UnpackTree extracts raw into dest (which must not exist), refuses unsafe
// entries, verifies identity.Tree(dest) == wantHash, and seals dest read-only.
func UnpackTree(raw []byte, dest, wantHash string) error {
	if len(raw) > MaxArchiveBytes {
		return errors.New("object archive exceeds size limit")
	}
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		return errors.New("object destination already exists")
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dest), ".obj-")
	if err != nil {
		return err
	}
	defer func() {
		makeWritable(tmp)
		os.RemoveAll(tmp)
	}()

	tr := tar.NewReader(bytes.NewReader(raw))
	var total int64
	seen := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return errors.New("malformed object archive")
		}
		name := strings.TrimSuffix(hdr.Name, "/")
		if name == "" || name == "." || !filepath.IsLocal(filepath.FromSlash(name)) || strings.Contains(name, "\\") {
			return errors.New("unsafe path in object archive")
		}
		if seen[name] {
			return errors.New("duplicate path in object archive")
		}
		seen[name] = true
		target := filepath.Join(tmp, filepath.FromSlash(name))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			total += hdr.Size
			if hdr.Size < 0 || total > MaxArchiveBytes {
				return errors.New("object archive exceeds size limit")
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return err
			}
			mode := os.FileMode(0o600)
			if hdr.Mode&0o100 != 0 {
				mode = 0o700
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			n, err := io.Copy(f, io.LimitReader(tr, hdr.Size+1))
			cerr := f.Close()
			if err != nil || cerr != nil || n != hdr.Size {
				return errors.New("truncated or invalid object entry")
			}
		default:
			return errors.New("object archive must contain only regular files and directories")
		}
	}
	got, err := identity.Tree(tmp)
	if err != nil {
		return err
	}
	if got != wantHash {
		return errors.New("object hash mismatch")
	}
	if err := makeReadOnly(tmp); err != nil {
		return err
	}
	return os.Rename(tmp, dest)
}

func makeWritable(root string) {
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			return os.Chmod(path, 0o700)
		}
		return err
	})
}

func makeReadOnly(root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		return os.Chmod(path, info.Mode().Perm()&^0o222)
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chmod(dirs[i], 0o500); err != nil {
			return err
		}
	}
	return nil
}
