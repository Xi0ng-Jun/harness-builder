package experiment

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"

	"harness-builder/internal/identity"
)

var researcherName = regexp.MustCompile(`^r(0|[1-9][0-9]*)$`)

func researcherCredential(name string) bool {
	base := strings.ToLower(name)
	return strings.HasPrefix(base, ".env.") || base == ".env" || base == "site.toml" ||
		base == "credentials.json" || base == "id_rsa" || base == "id_ed25519"
}

func researcherPathWithoutLinks(path string) error {
	if path == "" {
		return errors.New("Use a researcher directory without links")
	}
	current := "."
	if filepath.IsAbs(path) {
		current = string(filepath.Separator)
		path = strings.TrimPrefix(path, current)
	}
	for _, part := range strings.Split(path, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("Use a researcher directory without links")
		}
	}
	return nil
}

// researcherTree validates a researcher directory and returns its tree digest
// and optional GUIDE.md. Empty directories are valid, including initial r0.
func researcherTree(path string) (hash, guide string, err error) {
	if err = researcherPathWithoutLinks(path); err != nil {
		return "", "", err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", "", errors.New("Use a researcher directory without links")
	}
	err = filepath.WalkDir(path, func(file string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if file == path {
			return nil
		}
		rel, err := filepath.Rel(path, file)
		if err != nil {
			return err
		}
		name := entry.Name()
		if name == ".git" || name == "__pycache__" {
			return fmt.Errorf("Exclude %s from researcher", name)
		}
		if researcherCredential(name) {
			return errors.New("exclude credential files from researcher")
		}
		if rel == "start" {
			if os.Getenv("HB_TRUSTED_NATIVE") != "1" {
				return errors.New("Custom researcher start is not supported")
			}
			sinfo, serr := entry.Info()
			if serr != nil || sinfo.Mode()&os.ModeSymlink != 0 || !sinfo.Mode().IsRegular() || sinfo.Mode()&0o111 == 0 {
				return errors.New("Custom researcher start must be an ordinary executable file")
			}
			if st, ok := sinfo.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 {
				return errors.New("Custom researcher start must be an ordinary executable file without links")
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("Use a researcher directory without links")
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return errors.New("Researcher must contain only ordinary files without links")
		}
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 {
			return errors.New("Researcher must contain only ordinary files without links")
		}
		return nil
	})
	if err != nil {
		return "", "", err
	}
	guidePath := filepath.Join(path, "GUIDE.md")
	guideInfo, err := os.Lstat(guidePath)
	if err == nil {
		if !guideInfo.Mode().IsRegular() || guideInfo.Mode()&os.ModeSymlink != 0 {
			return "", "", errors.New("GUIDE.md must be an ordinary file")
		}
		if guideInfo.Size() > 32768 {
			return "", "", errors.New("Use a short GUIDE.md (<=32 KiB); keep details in separate files")
		}
		raw, err := os.ReadFile(guidePath)
		if err != nil {
			return "", "", err
		}
		if len(raw) > 32768 || !utf8.Valid(raw) {
			return "", "", errors.New("GUIDE.md must be UTF-8 text up to 32 KiB")
		}
		guide = string(raw)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	hash, err = identity.Tree(path)
	if err != nil {
		return "", "", err
	}
	return hash, guide, nil
}

// verifyResearcher checks the recorded metadata against the stored version
// metadata file and validates the snapshot directory digest.
func verifyResearcher(state string, meta Object) (string, error) {
	version, _ := meta["version"].(string)
	if !researcherName.MatchString(version) {
		return "", errors.New("invalid recorded researcher version")
	}
	dir := filepath.Join(state, "researcher/versions", version)
	if err := researcherPathWithoutLinks(dir); err != nil {
		return "", err
	}
	metadataPath := dir + ".json"
	info, err := os.Lstat(metadataPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("Invalid researcher metadata")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 {
		return "", errors.New("Invalid researcher metadata")
	}
	file, err := os.OpenFile(metadataPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", errors.New("Invalid researcher metadata")
	}
	defer file.Close()
	current, err := file.Stat()
	if err != nil || !os.SameFile(info, current) || !current.Mode().IsRegular() {
		return "", errors.New("Invalid researcher metadata")
	}
	if st, ok := current.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 {
		return "", errors.New("Invalid researcher metadata")
	}
	raw, err := io.ReadAll(io.LimitReader(file, 65537))
	if err != nil {
		return "", err
	}
	if len(raw) > 65536 {
		return "", errors.New("oversized researcher metadata")
	}
	record, err := identity.Decode(raw)
	if err != nil || !reflect.DeepEqual(meta, record) {
		return "", fmt.Errorf("Researcher %s differs from its recorded metadata", version)
	}
	hash, guide, err := researcherTree(dir)
	if err != nil {
		return "", err
	}
	want, ok := meta["hash"].(string)
	if !ok || hash != want {
		return "", fmt.Errorf("Researcher %s differs from its recorded hash", version)
	}
	return guide, nil
}
