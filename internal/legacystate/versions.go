package legacystate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"harness-builder/internal/identity"
)

// VersionPath returns state/harness/versions/<ver>.
func VersionPath(s *State, ver string) string {
	return filepath.Join(s.Root, "harness", "versions", ver)
}

// SaveHarness snapshots src into harness/versions/vN and records harness_saved.
// Identical content reuses the existing version.
func SaveHarness(s *State, src, note string) (Object, error) {
	hash, err := identity.Tree(src)
	if err != nil {
		return nil, err
	}
	recs, err := s.Entries()
	if err != nil {
		return nil, err
	}
	count := 0
	for _, r := range recs {
		if r.Kind != "harness_saved" {
			continue
		}
		var obj Object
		if json.Unmarshal(r.Data, &obj) == nil {
			if obj["hash"] == hash {
				return obj, nil
			}
			count++
		}
	}
	ver := fmt.Sprintf("v%d", count)
	dest := VersionPath(s, ver)
	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(parent, ".save-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	if err := copyEntry(src, tmp); err != nil {
		return nil, err
	}
	if got, err := identity.Tree(tmp); err != nil || got != hash {
		return nil, errors.New("harness changed while saving")
	}
	if err := os.Rename(tmp, dest); err != nil {
		return nil, err
	}
	_ = sealReadOnly(dest)
	meta := Object{"version": ver, "hash": hash, "note": note, "created": time.Now().UTC().Format(time.RFC3339)}
	if err := s.Append("harness_saved", meta); err != nil {
		return nil, err
	}
	return meta, nil
}

// VerifyVersions checks that every recorded harness_saved version still matches its hash.
func VerifyVersions(s *State) ([]string, error) {
	recs, err := s.Entries()
	if err != nil {
		return nil, err
	}
	var problems []string
	for _, r := range recs {
		if r.Kind != "harness_saved" {
			continue
		}
		var obj Object
		if json.Unmarshal(r.Data, &obj) != nil {
			problems = append(problems, "corrupt harness_saved record")
			continue
		}
		ver, _ := obj["version"].(string)
		want, _ := obj["hash"].(string)
		got, err := identity.Tree(VersionPath(s, ver))
		if err != nil {
			problems = append(problems, fmt.Sprintf("version %s: %v", ver, err))
		} else if got != want {
			problems = append(problems, fmt.Sprintf("version %s hash mismatch", ver))
		}
	}
	return problems, nil
}

func sealReadOnly(root string) error {
	return filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.Chmod(p, info.Mode().Perm()&0o555)
	})
}
