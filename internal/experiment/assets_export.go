package experiment

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"harness-builder/internal/identity"
	"harness-builder/internal/knowledge"
	"harness-builder/internal/ledger"
	"harness-builder/internal/skills"
)

type savedResearcherRecord struct {
	version string
	seq     int
	meta    Object
}

// ExportResearcher exports a verified researcher snapshot rN into dest with a
// manifest.json recording its hash, parent, source experiment, record sequence,
// note, and file diff against its parent (docs/io-contract.md §3.3).
func ExportResearcher(state, dest, version string) (Object, error) {
	version = strings.TrimSpace(version)
	if !researcherName.MatchString(version) {
		return nil, fmt.Errorf("invalid researcher version %q (expected r0, r1, ...)", version)
	}
	absState, err := resolveArchiveState(state)
	if err != nil {
		return nil, err
	}
	target, existed, err := experienceExportTarget(absState, dest)
	if err != nil {
		return nil, err
	}
	records, selected, expID, err := loadSavedResearchers(absState)
	if err != nil {
		return nil, err
	}
	_ = selected
	var chosen *savedResearcherRecord
	chosenIdx := -1
	for i := range records {
		if records[i].version == version {
			chosen = &records[i]
			chosenIdx = i
			break
		}
	}
	if chosen == nil {
		return nil, fmt.Errorf("no recorded researcher %q", version)
	}
	if _, err := verifyResearcher(absState, chosen.meta); err != nil {
		return nil, err
	}
	hash, _ := chosen.meta["hash"].(string)
	note, _ := chosen.meta["note"].(string)

	var parent any
	diff := Object{"added": []string{}, "changed": []string{}, "removed": []string{}}
	if version != "r0" {
		parentVer, _ := chosen.meta["parent"].(string)
		if !researcherName.MatchString(parentVer) && chosenIdx > 0 {
			parentVer = records[chosenIdx-1].version
		}
		if researcherName.MatchString(parentVer) && parentVer != version {
			parent = parentVer
			parentDir := filepath.Join(absState, "researcher/versions", parentVer)
			currDir := filepath.Join(absState, "researcher/versions", version)
			if dObj, derr := computeTreeFileDiff(parentDir, currDir); derr == nil {
				diff = dObj
			}
		}
	}

	parentDir := filepath.Dir(target)
	createdParents, err := experienceMakeParents(parentDir)
	if err != nil {
		return nil, err
	}
	cleanupParents := func() {
		for i := len(createdParents) - 1; i >= 0; i-- {
			_ = os.Remove(createdParents[i])
		}
	}
	stage, err := os.MkdirTemp(parentDir, ".researcher-export-")
	if err != nil {
		cleanupParents()
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(stage)
			cleanupParents()
		}
	}()

	srcDir := filepath.Join(absState, "researcher/versions", version)
	err = filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == srcDir {
			return nil
		}
		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}
		if rel == "manifest.json" {
			return nil
		}
		dst := filepath.Join(stage, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o700)
		}
		raw, err := archiveReadRegular(p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := os.FileMode(0o600)
		if info.Mode()&0o111 != 0 {
			mode = 0o700
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		return os.WriteFile(dst, raw, mode)
	})
	if err != nil {
		return nil, err
	}

	manifest := Object{
		"schema_version":    1,
		"kind":              "researcher_package",
		"version":           version,
		"hash":              "sha256:" + hash,
		"parent":            parent,
		"source_experiment": expID,
		"record":            chosen.seq,
		"note":              note,
		"diff":              diff,
	}
	if err := writeArchiveJSON(filepath.Join(stage, "manifest.json"), manifest); err != nil {
		return nil, err
	}
	if err := commitArchiveStage(stage, target, existed); err != nil {
		return nil, err
	}
	committed = true
	return Object{
		"schema_version": 1,
		"stage":          "researcher_export",
		"ready":          true,
		"issues":         []any{},
		"next_action":    "review_export",
		"experiment":     expID,
		"version":        version,
		"hash":           "sha256:" + hash,
		"export":         target,
		"manifest":       filepath.Join(target, "manifest.json"),
	}, nil
}

// ListResearchers returns verified researcher snapshots recorded in state.
func ListResearchers(state string) (Object, error) {
	absState, err := resolveArchiveState(state)
	if err != nil {
		return nil, err
	}
	records, selected, expID, err := loadSavedResearchers(absState)
	if err != nil {
		return nil, err
	}
	versions := make([]Object, 0, len(records))
	for _, r := range records {
		if _, err := verifyResearcher(absState, r.meta); err != nil {
			return nil, err
		}
		versions = append(versions, Object{
			"version": r.version,
			"hash":    "sha256:" + fmt.Sprint(r.meta["hash"]),
			"record":  r.seq,
			"note":    r.meta["note"],
			"created": r.meta["created"],
		})
	}
	action := "none"
	if len(versions) > 0 {
		action = "review_researcher"
	}
	return Object{
		"experiment":  expID,
		"selected":    selected,
		"versions":    versions,
		"next_action": action,
	}, nil
}

// ListAssets summarizes all exportable assets available from projectRoot and
// an optional experiment state directory (docs/io-contract.md §7).
func ListAssets(projectRoot, state string) (Object, error) {
	var expID any
	var deliveryAsset, archiveAsset, baselineAsset any
	researchers := []Object{}
	experiences := []Object{}
	skillRoots := []string{}
	if strings.TrimSpace(projectRoot) != "" {
		skillRoots = append(skillRoots, filepath.Join(projectRoot, ".hb", "skills"))
		baseDir := filepath.Join(projectRoot, "private", "baseline")
		if info, err := os.Lstat(baseDir); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			if digest, herr := identity.ArchiveTree(baseDir); herr == nil {
				baselineAsset = Object{"directory": baseDir, "sha256": digest}
			}
		}
	}
	if strings.TrimSpace(state) != "" {
		if absState, err := resolveArchiveState(state); err == nil {
			skillRoots = append(skillRoots, filepath.Join(absState, "skills"))
			var facts reportFacts
			if res, rerr := readResults(absState, false, &facts); rerr == nil {
				resolvedID := resolveArchiveExperimentID(absState, nil, facts.scenario != nil)
				if outcome, ok := res["outcome"].(Object); ok {
					if idStr, _ := outcome["id"].(string); idStr != "" && idStr != "scenario" {
						resolvedID = idStr
					}
				}
				expID = resolvedID
				entries := 0
				if lObj, ok := res["ledger"].(Object); ok {
					entries, _ = deliveryInt(lObj["entries"])
				}
				archiveAsset = Object{
					"experiment": resolvedID,
					"stage":      res["stage"],
					"entries":    entries,
					"exportable": true,
				}
				if del, ok := res["delivery"].(Object); ok {
					if done, ok := del["delivered"].(Object); ok && done != nil &&
						done["folder_matches_hash"] == true && done["manifest_matches_hash"] == true {
						deliveryAsset = Object{
							"version":    done["version"],
							"hash":       archivePrefixHash(fmt.Sprint(done["hash"])),
							"record":     done["record"],
							"exportable": true,
						}
					}
				}
			}
			if rRecords, selected, rExp, rerr := loadSavedResearchers(absState); rerr == nil {
				if expID == nil && rExp != "" {
					expID = rExp
				}
				for _, r := range rRecords {
					if _, verr := verifyResearcher(absState, r.meta); verr == nil {
						researchers = append(researchers, Object{
							"version":  r.version,
							"hash":     "sha256:" + fmt.Sprint(r.meta["hash"]),
							"record":   r.seq,
							"selected": r.version == selected,
							"note":     r.meta["note"],
							"created":  r.meta["created"],
						})
					}
				}
			}
			if eSaves, eExp, _, _, eerr := readExperienceLedger(absState); eerr == nil {
				if expID == nil && eExp != "" {
					expID = eExp
				}
				for _, es := range eSaves {
					if row, verr := knowledge.Verify(absState, es.meta); verr == nil {
						kind := strings.TrimSpace(experienceString(row, "experience_type"))
						if kind == "" {
							kind = "note"
						}
						experiences = append(experiences, Object{
							"version":         es.version,
							"hash":            "sha256:" + fmt.Sprint(row["hash"]),
							"record":          es.seq,
							"experience_type": kind,
							"created":         row["created"],
						})
					}
				}
			}
		}
	}
	skillEntries, err := skills.List(skillRoots...)
	if err != nil {
		return nil, err
	}
	action := "none"
	if deliveryAsset != nil || archiveAsset != nil || len(researchers) > 0 || len(experiences) > 0 || len(skillEntries) > 0 {
		action = "export_assets"
	}
	return Object{
		"schema_version": 1,
		"stage":          "assets",
		"ready":          true,
		"issues":         []any{},
		"next_action":    action,
		"experiment":     expID,
		"delivery":       deliveryAsset,
		"archive":        archiveAsset,
		"researchers":    researchers,
		"experience":     experiences,
		"skills":         skillEntries,
		"baseline":       baselineAsset,
	}, nil
}

func loadSavedResearchers(absState string) ([]savedResearcherRecord, string, string, error) {
	var records []savedResearcherRecord
	var selected string
	var expStarted Object
	hasScenario := false
	_, err := ledger.Read(filepath.Join(absState, "ledger"), func(e ledger.Record) error {
		decoded, err := identity.Decode(e.Data)
		if err != nil {
			return err
		}
		data, ok := decoded.(Object)
		if !ok {
			return errors.New("invalid ledger payload")
		}
		switch e.Kind {
		case "experiment_started":
			if expStarted == nil {
				expStarted = data
			}
		case "scenario":
			hasScenario = true
		case "researcher_saved":
			ver, _ := data["version"].(string)
			records = append(records, savedResearcherRecord{version: ver, seq: e.Seq, meta: data})
			if selected == "" {
				selected = ver
			}
		case "researcher_selected":
			if ver, _ := data["version"].(string); ver != "" {
				selected = ver
			}
		}
		return nil
	})
	if err != nil {
		return nil, "", "", err
	}
	expID := resolveArchiveExperimentID(absState, expStarted, hasScenario)
	return records, selected, expID, nil
}

func computeTreeFileDiff(oldDir, newDir string) (Object, error) {
	empty := Object{"added": []string{}, "changed": []string{}, "removed": []string{}}
	for _, dir := range []string{oldDir, newDir} {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			return empty, nil
		}
	}
	result, err := versionDiff(oldDir, newDir)
	if err != nil {
		return nil, err
	}
	added, changed, removed := []string{}, []string{}, []string{}
	changes, _ := result["changes"].([]any)
	for _, raw := range changes {
		row, ok := raw.(Object)
		if !ok {
			continue
		}
		name, _ := row["file"].(string)
		if name == "" {
			continue
		}
		before, after := row["before"], row["after"]
		switch {
		case before == nil && after != nil:
			added = append(added, name)
		case before != nil && after == nil:
			removed = append(removed, name)
		case before != nil && after != nil:
			changed = append(changed, name)
		}
	}
	return Object{"added": added, "changed": changed, "removed": removed}, nil
}
