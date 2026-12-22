package productinstall

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"harness-builder/internal/configfile"
	"harness-builder/internal/products"
)

var forbiddenMetadata = map[string]bool{
	".git":              true,
	".npmrc":            true,
	".env":              true,
	".credentials.yaml": true,
}

func expandPath(raw string) (string, error) {
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		raw = filepath.Join(home, raw[1:])
	}
	return filepath.Abs(raw)
}

// validateDest inspects dest without modifying it. Returns (resolved, nonempty, err).
func validateDest(dest string) (string, bool, error) {
	if strings.TrimSpace(dest) == "" {
		return "", false, errors.New("destination path cannot be empty")
	}
	abs, err := expandPath(dest)
	if err != nil {
		return "", false, err
	}
	linfo, err := os.Lstat(abs)
	if os.IsNotExist(err) {
		return abs, false, nil
	}
	if err != nil {
		return "", false, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		target, _ := os.Readlink(abs)
		return "", false, fmt.Errorf("%s exists and is a symbolic link to %s; choose a new or empty directory", abs, target)
	}
	if !linfo.IsDir() {
		return "", false, fmt.Errorf("%s exists and is not a directory; choose a new or empty directory", abs)
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return "", false, err
	}
	return abs, len(entries) > 0, nil
}

func checkExistingReceipt(dest string, spec Spec, desc products.Descriptor) (*Receipt, bool, error) {
	raw, err := os.ReadFile(filepath.Join(dest, ReceiptFile))
	if err != nil {
		return nil, false, fmt.Errorf("%s exists and is not empty; choose a new or empty directory", dest)
	}
	var r Receipt
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, false, fmt.Errorf("%s exists and is not empty (invalid %s); choose a new or empty directory", dest, ReceiptFile)
	}
	if r.Product != spec.Name || r.Version != spec.Version {
		return nil, false, fmt.Errorf("%s exists and is not empty (receipt is %s@%s, expected %s@%s)", dest, r.Product, r.Version, spec.Name, spec.Version)
	}
	if prob := products.RuntimeProblem(dest, desc); prob != "" {
		return nil, false, fmt.Errorf("%s exists with matching receipt but runtime is invalid: %s", dest, prob)
	}
	if r.LauncherSHA256 == "" {
		return nil, false, fmt.Errorf("%s exists with incomplete receipt (missing launcher_sha256)", dest)
	}
	entry := filepath.Join(dest, filepath.FromSlash(desc.Program))
	sum, err := fileSHA256(entry)
	if err != nil || !strings.EqualFold(sum, r.LauncherSHA256) {
		return nil, false, fmt.Errorf("%s exists with matching receipt but launcher checksum changed", dest)
	}
	r.Dest = dest
	r.Executable = entry
	r.SiteTOML = SiteTOML(spec.Name, dest)
	r.Reused = true
	return &r, true, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func fileSHA512Base64(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha512.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(h.Sum(nil)), nil
}

func lookupExpectedSHA256(tgzPath, explicit, searchDir string) (string, bool, error) {
	if explicit = strings.TrimSpace(explicit); explicit != "" {
		return strings.ToLower(explicit), true, nil
	}
	if raw, err := os.ReadFile(tgzPath + ".sha256"); err == nil {
		fields := strings.Fields(string(raw))
		if len(fields) == 0 {
			return "", false, fmt.Errorf("%s.sha256 is empty", tgzPath)
		}
		return strings.ToLower(fields[0]), true, nil
	}
	sumsPath := filepath.Join(searchDir, "SHA256SUMS")
	f, err := os.Open(sumsPath)
	if err != nil {
		return "", false, nil
	}
	defer f.Close()
	base := filepath.Base(tgzPath)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 2 && strings.TrimPrefix(fields[1], "*") == base {
			return strings.ToLower(fields[0]), true, nil
		}
	}
	return "", false, scanner.Err()
}

func verifyExpectedSHA256(tgzPath, explicit, searchDir string) error {
	want, has, err := lookupExpectedSHA256(tgzPath, explicit, searchDir)
	if err != nil || !has {
		return err
	}
	got, err := fileSHA256(tgzPath)
	if err != nil {
		return err
	}
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("SHA-256 mismatch for %s: got %s, want %s", filepath.Base(tgzPath), got, want)
	}
	return nil
}

func writeReceipt(dest string, r *Receipt) error {
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return configfile.Replace(filepath.Join(dest, ReceiptFile), raw)
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode.Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(dst, mode.Perm())
	}
	return err
}

func checkPortableTree(root string) error {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		if forbiddenMetadata[d.Name()] {
			return fmt.Errorf("unexpected private metadata in package installation: %s", p)
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if filepath.IsAbs(link) {
				return fmt.Errorf("nonportable absolute symlink: %s", p)
			}
			target, err := filepath.EvalSymlinks(p)
			if err != nil {
				return fmt.Errorf("broken symlink in package installation: %s", p)
			}
			rel, err := filepath.Rel(realRoot, target)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
				return fmt.Errorf("nonportable dependency symlink escaping root: %s", p)
			}
			return nil
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unexpected special file in package installation: %s", p)
		}
		return nil
	})
}

func copyTree(src, dst string) error {
	if err := checkPortableTree(src); err != nil {
		return err
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == src {
			return nil
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case info.IsDir():
			return os.MkdirAll(target, 0o755)
		case info.Mode().IsRegular():
			return copyFile(p, target, info.Mode())
		default:
			return fmt.Errorf("unsupported file type: %s", p)
		}
	})
}

func extractTGZ(tgzPath, dst string) error {
	f, err := os.Open(tgzPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("invalid gzip tarball %s: %w", filepath.Base(tgzPath), err)
	}
	defer gz.Close()
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("invalid tar archive %s: %w", filepath.Base(tgzPath), err)
		}
		clean := filepath.Clean(hdr.Name)
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
			return fmt.Errorf("tarball entry escapes destination: %s", hdr.Name)
		}
		if clean == "." {
			continue
		}
		base := filepath.Base(clean)
		if forbiddenMetadata[base] {
			return fmt.Errorf("unexpected private metadata in tarball: %s", hdr.Name)
		}
		target := filepath.Join(dst, clean)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode).Perm()
			if mode == 0 {
				mode = 0o644
			}
			out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			_, cerr := io.Copy(out, tr)
			if err := errors.Join(cerr, out.Close()); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if filepath.IsAbs(hdr.Linkname) {
				return fmt.Errorf("tarball symlink must be relative: %s", hdr.Name)
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(target), hdr.Linkname))
			rel, err := filepath.Rel(dst, resolved)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
				return fmt.Errorf("tarball symlink escapes destination: %s", hdr.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported tar entry type for %s", hdr.Name)
		}
	}
	return nil
}
