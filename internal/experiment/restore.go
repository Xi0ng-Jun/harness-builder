package experiment

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"harness-builder/internal/identity"
)

// restoreCandidate copies a verified candidate tree into a new writable
// workspace directory. The caller owns event and metadata records.
func restoreCandidate(source, workspace, relative, hash string) error {
	parts, err := restoreCandidateParts(relative)
	if err != nil {
		return err
	}
	if err = restoreVerifyCandidate(source, hash); err != nil {
		return err
	}
	absSource, err := filepath.Abs(source)
	if err != nil {
		return errors.New("Use a new workspace path outside harness/")
	}
	absTarget, err := filepath.Abs(filepath.Join(workspace, filepath.Join(parts...)))
	if err != nil || absTarget == absSource || strings.HasPrefix(absTarget, absSource+string(os.PathSeparator)) {
		return errors.New("Use a new workspace path outside harness/")
	}
	child, err := restoreOpenTarget(workspace, parts)
	if err != nil {
		return errors.New("Restore needs a new writable directory without links")
	}
	defer syscall.Close(child)
	dest := fmt.Sprintf("/proc/self/fd/%d/.", child)
	if err = restoreCopyTree(source, dest); err != nil {
		return errors.New("Restore needs a new writable directory without links")
	}
	got, err := identity.Tree(dest)
	if err != nil || got != hash {
		return errors.New("Restored content differs from the saved version")
	}
	return nil
}

func restoreCandidateParts(relative string) ([]string, error) {
	if relative == "" || !utf8.ValidString(relative) || strings.IndexByte(relative, 0) >= 0 ||
		filepath.IsAbs(relative) || strings.HasPrefix(relative, "/") {
		return nil, errors.New("Use a new workspace path outside harness/")
	}
	var parts []string
	for _, part := range strings.Split(relative, "/") {
		switch part {
		case "", ".":
			continue
		case "..":
			return nil, errors.New("Use a new workspace path outside harness/")
		default:
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 || parts[0] == "harness" {
		return nil, errors.New("Use a new workspace path outside harness/")
	}
	return parts, nil
}

func restoreVerifyCandidate(source, hash string) error {
	info, err := os.Lstat(source)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("Version content does not match its recorded hash")
	}
	got, err := identity.Tree(source)
	if err != nil || got != hash {
		return errors.New("Version content does not match its recorded hash")
	}
	err = filepath.WalkDir(source, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == source {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("Restore requires a version without links")
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return errors.New("Restore requires a version without links")
		}
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}

func restoreOpenTarget(workspace string, parts []string) (int, error) {
	flags := syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
	parent, err := syscall.Open(workspace, flags, 0)
	if err != nil {
		return -1, err
	}
	for _, part := range parts[:len(parts)-1] {
		if err = syscall.Mkdirat(parent, part, 0700); err != nil && !errors.Is(err, syscall.EEXIST) {
			syscall.Close(parent)
			return -1, err
		}
		child, err := syscall.Openat(parent, part, flags, 0)
		if err != nil {
			syscall.Close(parent)
			return -1, err
		}
		syscall.Close(parent)
		parent = child
	}
	leaf := parts[len(parts)-1]
	if err = syscall.Mkdirat(parent, leaf, 0700); err != nil {
		syscall.Close(parent)
		return -1, err
	}
	child, err := syscall.Openat(parent, leaf, flags, 0)
	syscall.Close(parent)
	if err != nil {
		return -1, err
	}
	return child, nil
}

func restoreCopyTree(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("Restore requires a version without links")
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		info, err := entry.Info()
		if err != nil {
			return err
		}
		srcPath := filepath.Join(src, name)
		dstPath := filepath.Join(dst, name)
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			return errors.New("Restore requires a version without links")
		case info.IsDir():
			if err = os.Mkdir(dstPath, 0700); err != nil {
				return err
			}
			if err = restoreCopyTree(srcPath, dstPath); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err = restoreCopyFile(srcPath, dstPath, info.Mode()&0111 != 0); err != nil {
				return err
			}
		default:
			return errors.New("Restore requires a version without links")
		}
	}
	return nil
}

func restoreCopyFile(src, dst string, executable bool) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("Restore requires a version without links")
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil && executable {
		err = out.Chmod(0700)
	}
	return errors.Join(err, out.Close())
}
