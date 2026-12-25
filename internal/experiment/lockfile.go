package experiment

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
)

// writeInitialLockFile persists state/lock.json at experiment initialization
// per docs/io-contract.md §1.2. It records content hashes of all frozen inputs
// and inherited assets so Verify can detect mid-run or post-run tampering.
func (s *Session) writeInitialLockFile(scenarioHash string, split Object) error {
	p := s.Plan
	expID := "scenario"
	if p.Experiment != nil {
		if id, _ := p.Experiment["id"].(string); id != "" {
			expID = id
		}
	}
	splitHash, _ := split["hash"].(string)
	lock := buildRunLockFromInputs(expID, p.ID, scenarioHash, splitHash, p.Inputs, p.Summary)
	raw, err := identity.Canonical(lock)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	lockPath := filepath.Join(s.State, "lock.json")
	if err := configfile.Create(lockPath, raw); err != nil {
		return err
	}
	return os.Chmod(lockPath, 0o400)
}

func buildRunLockFromInputs(expID, planID, scenarioHash, splitHash string, inputs, summary Object) Object {
	in := Object{}
	if h := archivePrefixHash(scenarioHash); h != "" {
		in["scenario"] = Object{"hash": h}
	}
	if h := archivePrefixHash(splitHash); h != "" {
		in["split"] = Object{"hash": h}
	}
	if inputs != nil {
		if evalID, _ := inputs["evaluation_id"].(string); evalID != "" {
			in["evaluation"] = Object{"id": archivePrefixHash(evalID)}
		}
		if hHash, _ := inputs["harness"].(string); hHash != "" {
			in["harness"] = Object{"version": "v0", "hash": archivePrefixHash(hHash)}
		}
	}
	models := Object{}
	if summary != nil {
		if sm, ok := summary["models"].(Object); ok {
			if sv, _ := sm["solver"].(string); sv != "" {
				models["solver"] = sv
			}
			if dv, _ := sm["developer"].(string); dv != "" {
				models["developer"] = dv
			}
		}
	}
	if len(models) == 0 && inputs != nil {
		if prods, ok := inputs["products"].(Object); ok {
			if sv, ok := prods["solver"].(Object); ok {
				if m, _ := sv["model"].(string); m != "" {
					models["solver"] = m
				}
			}
			if dv, ok := prods["developer"].(Object); ok {
				if m, _ := dv["model"].(string); m != "" {
					models["developer"] = m
				}
			}
		}
	}
	if len(models) > 0 {
		in["models"] = models
	}
	if inputs != nil {
		if lim, ok := inputs["limits"].(Object); ok {
			limitsOut := Object{}
			for _, k := range []string{"dev_seconds", "run_seconds", "parallel_runs"} {
				if v, exists := lim[k]; exists && v != nil {
					limitsOut[k] = v
				}
			}
			if db, ok := lim["dev_budget"].(Object); ok {
				if req, exists := db["requests"]; exists && req != nil {
					limitsOut["requests"] = req
				}
			}
			if len(limitsOut) > 0 {
				in["limits"] = limitsOut
			}
		}
	}
	assetsOut := Object{"experience": []any{}, "skills": []any{}}
	if inputs != nil {
		if rawAssets, ok := inputs["assets"].(Object); ok {
			if res, ok := rawAssets["researcher"].(Object); ok {
				rEntry := Object{"version": res["version"], "hash": archivePrefixHash(fmt.Sprint(res["hash"]))}
				if src, _ := res["source_experiment"].(string); src != "" {
					rEntry["source_experiment"] = src
				}
				in["researcher"] = rEntry
			}
			if exp, ok := rawAssets["experience"].([]any); ok {
				assetsOut["experience"] = exp
			}
			if sk, ok := rawAssets["skills"].([]any); ok {
				assetsOut["skills"] = sk
			}
			if mp, ok := rawAssets["memory_pack"].(Object); ok {
				assetsOut["memory_pack"] = mp
			}
		}
	}
	in["assets"] = assetsOut
	out := Object{
		"schema_version": 1,
		"kind":           "run_lock",
		"experiment":     expID,
		"inputs":         in,
	}
	if planID != "" {
		out["plan_id"] = archivePrefixHash(planID)
	}
	return out
}

func verifyLockAndAssets(state string, f *reportFacts) []string {
	problems := []string{}
	lockPath := filepath.Join(state, "lock.json")
	_, statErr := os.Lstat(lockPath)
	hasAssets := f != nil && f.inputs != nil && f.inputs["assets"] != nil
	if errors.Is(statErr, os.ErrNotExist) && !hasAssets {
		return problems
	}
	if _, err := identity.File(lockPath); err != nil {
		return []string{"missing or linked lock.json"}
	}
	raw, err := os.ReadFile(lockPath)
	if err != nil {
		return []string{"unreadable lock.json"}
	}
	decoded, err := identity.Decode(raw)
	lockObj, ok := decoded.(Object)
	if err != nil || !ok || lockObj["kind"] != "run_lock" {
		return []string{"invalid lock.json format"}
	}
	if f != nil && f.planID != "" {
		if gotPlan, _ := lockObj["plan_id"].(string); gotPlan != archivePrefixHash(f.planID) {
			problems = append(problems, "lock.json plan_id differs from accepted plan")
		}
	}
	lockInputs, _ := lockObj["inputs"].(Object)
	if lockInputs == nil {
		return append(problems, "lock.json missing inputs")
	}
	if f != nil && f.scenario != nil {
		if sc, ok := lockInputs["scenario"].(Object); ok {
			if sc["hash"] != archivePrefixHash(archiveString(f.scenario, "hash")) {
				problems = append(problems, "lock.json scenario hash differs from ledger")
			}
		}
	}
	if f != nil && f.split != nil {
		if sp, ok := lockInputs["split"].(Object); ok {
			if sp["hash"] != archivePrefixHash(archiveString(f.split, "hash")) {
				problems = append(problems, "lock.json split hash differs from ledger")
			}
		}
	}
	if f != nil && f.inputs != nil {
		if h, ok := lockInputs["harness"].(Object); ok {
			if h["hash"] != archivePrefixHash(archiveString(f.inputs, "harness")) {
				problems = append(problems, "lock.json harness hash differs from approval")
			}
		}
		if rawAssets, ok := f.inputs["assets"].(Object); ok {
			wantAssets := Object{"experience": []any{}, "skills": []any{}}
			if exp, ok := rawAssets["experience"].([]any); ok {
				wantAssets["experience"] = exp
			}
			if sk, ok := rawAssets["skills"].([]any); ok {
				wantAssets["skills"] = sk
			}
			if mp, ok := rawAssets["memory_pack"].(Object); ok {
				wantAssets["memory_pack"] = mp
			}
			if !sameStudy(lockInputs["assets"], wantAssets) {
				problems = append(problems, "lock.json assets differ from approved plan")
			}
			if wantRes, ok := rawAssets["researcher"].(Object); ok {
				gotRes, _ := lockInputs["researcher"].(Object)
				if gotRes == nil || gotRes["version"] != wantRes["version"] || gotRes["hash"] != archivePrefixHash(fmt.Sprint(wantRes["hash"])) {
					problems = append(problems, "lock.json researcher differs from approved plan")
				}
			}
		}
	}

	// Verify frozen inherited assets on disk match lock.json hashes.
	frozenAssetsRoot := filepath.Join(state, "frozen/assets")
	if res, ok := lockInputs["researcher"].(Object); ok && hasAssets {
		want := strings.TrimPrefix(fmt.Sprint(res["hash"]), "sha256:")
		dir := filepath.Join(frozenAssetsRoot, "researcher")
		if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
			problems = append(problems, "missing or linked frozen researcher asset")
		} else if got, err := identity.Tree(dir); err != nil || got != want {
			problems = append(problems, "frozen researcher asset differs from lock.json")
		}
	}
	if assetsObj, ok := lockInputs["assets"].(Object); ok {
		if expList, ok := assetsObj["experience"].([]any); ok && len(expList) > 0 {
			for i, rawExp := range expList {
				row, _ := rawExp.(Object)
				ver, _ := row["version"].(string)
				want := strings.TrimPrefix(fmt.Sprint(row["hash"]), "sha256:")
				dir := filepath.Join(frozenAssetsRoot, "experience", fmt.Sprintf("%06d-%s", i, ver))
				if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
					problems = append(problems, fmt.Sprintf("missing or linked frozen experience asset %d", i))
				} else if got, err := identity.Tree(dir); err != nil || got != want {
					problems = append(problems, fmt.Sprintf("frozen experience asset %s differs from lock.json", ver))
				}
			}
		}
		if skList, ok := assetsObj["skills"].([]any); ok && len(skList) > 0 {
			for _, rawSk := range skList {
				row, _ := rawSk.(Object)
				name, _ := row["name"].(string)
				want := strings.TrimPrefix(fmt.Sprint(row["hash"]), "sha256:")
				dir := filepath.Join(frozenAssetsRoot, "skills", name)
				if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
					problems = append(problems, fmt.Sprintf("missing or linked frozen skill asset %s", name))
				} else if got, err := identity.Tree(dir); err != nil || got != want {
					problems = append(problems, fmt.Sprintf("frozen skill asset %s differs from lock.json", name))
				}
			}
		}
		if mp, ok := assetsObj["memory_pack"].(Object); ok {
			want := strings.TrimPrefix(fmt.Sprint(mp["hash"]), "sha256:")
			mpPath := filepath.Join(frozenAssetsRoot, "memory_pack.json")
			if got, err := identity.File(mpPath); err != nil || got != want {
				problems = append(problems, "frozen memory_pack.json differs from lock.json")
			} else if rawMP, err := os.ReadFile(mpPath); err == nil {
				if sum := sha256.Sum256(rawMP); hex.EncodeToString(sum[:]) != want {
					problems = append(problems, "frozen memory_pack.json content hash mismatch")
				}
			}
		}
	}
	return problems
}

func stageInheritedWorkspaceAssets(state, workspace string) error {
	srcRoot := filepath.Join(state, "frozen/assets")
	info, err := os.Lstat(srcRoot)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("invalid frozen assets directory")
	}
	destRoot := filepath.Join(workspace, "inherited")
	if _, err := os.Lstat(destRoot); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return archiveCopySafeTree(srcRoot, destRoot)
}
