package legacystate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"harness-builder/internal/identity"
)

// AddMaterials copies paths into state/materials/NNNNNN and records material_added.
// Refused once any development session or exam has started.
func AddMaterials(s *State, paths []string, note string) ([]Object, error) {
	if len(paths) == 0 {
		return nil, errors.New("no material paths given")
	}
	if prev, err := s.Last("dev_session_started"); err != nil {
		return nil, err
	} else if prev != nil {
		return nil, errors.New("materials are no longer accepted after the first development session")
	}
	if prev, err := s.Last("exam_started"); err != nil {
		return nil, err
	} else if prev != nil {
		return nil, errors.New("an exam has been started in this state directory")
	}
	if _, err := os.Lstat(filepath.Join(s.Root, "frozen")); err == nil {
		return nil, errors.New("Plan frozen; new materials are no longer accepted")
	}
	matRoot := filepath.Join(s.Root, "materials")
	if err := os.MkdirAll(matRoot, 0o700); err != nil {
		return nil, err
	}
	recs, err := s.Entries()
	if err != nil {
		return nil, err
	}
	existing := map[string]bool{}
	count := 0
	for _, r := range recs {
		if r.Kind == "material_added" {
			var obj Object
			if json.Unmarshal(r.Data, &obj) == nil {
				if h, ok := obj["hash"].(string); ok {
					existing[h] = true
				}
				count++
			}
		}
	}
	var added []Object
	for _, raw := range paths {
		src, err := filepath.Abs(raw)
		if err != nil {
			return nil, err
		}
		if err := isRegularNoLink(src); err != nil {
			return nil, err
		}
		if s.Scenario != nil && (overlaps(src, s.Scenario.Root) || overlaps(src, s.Root)) {
			return nil, fmt.Errorf("material %s overlaps scenario or state directory", src)
		}
		info, err := os.Stat(src)
		if err != nil {
			return nil, err
		}
		var hash string
		if info.IsDir() {
			hash, err = identity.Tree(src)
		} else {
			hash, err = identity.File(src)
		}
		if err != nil {
			return nil, err
		}
		if existing[hash] {
			continue
		}
		slot := fmt.Sprintf("%06d", count)
		dest := filepath.Join(matRoot, slot)
		if err := copyEntry(src, dest); err != nil {
			return nil, err
		}
		entry := Object{"slot": slot, "name": filepath.Base(src), "hash": hash, "note": note, "is_dir": info.IsDir()}
		if err := s.Append("material_added", entry); err != nil {
			return nil, err
		}
		existing[hash] = true
		count++
		added = append(added, entry)
	}
	return added, nil
}

// VerifyMaterials checks all recorded material entries still match their digests.
func VerifyMaterials(s *State) ([]string, error) {
	recs, err := s.Entries()
	if err != nil {
		return nil, err
	}
	var problems []string
	matRoot := filepath.Join(s.Root, "materials")
	for _, r := range recs {
		if r.Kind != "material_added" {
			continue
		}
		var obj Object
		if json.Unmarshal(r.Data, &obj) != nil {
			problems = append(problems, "corrupt material_added record")
			continue
		}
		slot, _ := obj["slot"].(string)
		want, _ := obj["hash"].(string)
		isDir, _ := obj["is_dir"].(bool)
		p := filepath.Join(matRoot, slot)
		var got string
		if isDir {
			got, err = identity.Tree(p)
		} else {
			got, err = identity.File(p)
		}
		if err != nil {
			problems = append(problems, fmt.Sprintf("material %s: %v", slot, err))
		} else if got != want {
			problems = append(problems, fmt.Sprintf("material %s hash mismatch", slot))
		}
	}
	return problems, nil
}

func overlaps(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	sep := string(os.PathSeparator)
	return ca == cb || strings.HasPrefix(ca, cb+sep) || strings.HasPrefix(cb, ca+sep)
}

func copyEntry(src, dest string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("symlink not allowed: %s", src)
	}
	if info.IsDir() {
		if err := os.MkdirAll(dest, 0o700); err != nil {
			return err
		}
		entries, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := copyEntry(filepath.Join(src, e.Name()), filepath.Join(dest, e.Name())); err != nil {
				return err
			}
		}
		return nil
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("unsupported file type: %s", src)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm()&0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
