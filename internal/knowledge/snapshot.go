// Package knowledge verifies published developer experience without opening a writable repository.
package knowledge

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"syscall"

	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
)

type Object = map[string]any

var experienceID = regexp.MustCompile(`^e[0-9]+$`)

func Inventory(folder string) ([]Object, error) {
	if st, err := os.Lstat(folder); err != nil || !st.IsDir() {
		return nil, errors.New("Use an experience directory without links")
	}
	files := []Object{}
	err := filepath.WalkDir(folder, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch entry.Name() {
		case ".git", "__pycache__", ".env":
			return fmt.Errorf("Exclude %s from experience", entry.Name())
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return errors.New("Experience must contain only ordinary files without links")
		}
		rel, err := filepath.Rel(folder, path)
		if err != nil {
			return err
		}
		files = append(files, Object{"path": rel, "bytes": info.Size(), "executable": info.Mode()&0111 != 0})
		return nil
	})
	if err == nil && len(files) == 0 {
		return nil, errors.New("Empty experience directory")
	}
	return files, err
}

func Verify(state string, record Object) (Object, error) {
	version, _ := record["version"].(string)
	if !experienceID.MatchString(version) {
		return nil, errors.New("invalid recorded experience version")
	}
	dir := filepath.Join(state, "knowledge/versions", version)
	if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
		return nil, errors.New("Expected a recorded snapshot without links")
	}
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
		return nil, errors.New("Expected a recorded snapshot directory")
	}
	if _, err := identity.File(dir + ".json"); err != nil {
		return nil, errors.New("Invalid snapshot metadata")
	}
	raw, err := os.ReadFile(dir + ".json")
	if err != nil {
		return nil, err
	}
	value, err := identity.Decode(raw)
	if err != nil || !reflect.DeepEqual(record, value) {
		return nil, fmt.Errorf("Snapshot %s differs from its ledger record", version)
	}
	files, err := Inventory(dir)
	if err != nil {
		return nil, err
	}
	if hash, err := identity.Tree(dir); err != nil || hash != record["hash"] {
		return nil, fmt.Errorf("Snapshot %s differs from its ledger record", version)
	}
	row := maps.Clone(record)
	row["directory"], row["files"] = dir, files
	return row, nil
}

// Inspect never opens a writable repository or picks a version implicitly.
func Inspect(state, version string) (Object, error) {
	if version != "" && !experienceID.MatchString(version) {
		return nil, errors.New("No recorded experience with this name")
	}
	if real, err := filepath.EvalSymlinks(state); err != nil || real != state {
		return nil, errors.New("No experiment history here")
	}
	versions, citations := []Object{}, []Object{}
	var selected Object
	var record string
	_, err := ledger.Read(filepath.Join(state, "ledger"), func(e ledger.Record) error {
		if e.Kind != "experience_saved" && e.Kind != "experience_cited" {
			return nil
		}
		v, err := identity.Decode(e.Data)
		d, ok := v.(Object)
		if err != nil || !ok {
			return errors.New("invalid experience event")
		}
		if e.Kind == "experience_saved" {
			versions = append(versions, d)
			if d["version"] == version {
				if selected != nil {
					return errors.New("duplicate experience version")
				}
				selected, record = d, e.Hash
			}
		} else if hash, ok := d["hash"].(string); ok && selected != nil && d["version"] == version && hash == selected["hash"] {
			citations = append(citations, Object{"record": e.Seq, "sources": d["sources"]})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if version == "" {
		action := "none"
		if len(versions) > 0 {
			action = "review_experience"
		}
		return Object{"versions": versions, "next_action": action}, nil
	}
	if selected == nil {
		return nil, fmt.Errorf("No recorded snapshot '%s'", version)
	}
	row, err := Verify(state, selected)
	if err != nil {
		return nil, err
	}
	row["record"], row["citations"], row["next_action"] = record, citations, "review_files"
	return row, nil
}

// Source recognizes only the version directory itself, never its siblings or descendants.
func Source(path string) (string, string, bool) {
	versions, version := filepath.Dir(path), filepath.Base(path)
	repo := filepath.Dir(versions)
	return filepath.Dir(repo), version, filepath.Base(versions) == "versions" && filepath.Base(repo) == "knowledge" && experienceID.MatchString(version)
}
