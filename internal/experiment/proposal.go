package experiment

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
	"harness-builder/internal/knowledge"
	"harness-builder/internal/ledger"
	"harness-builder/internal/skills"
)

const proposalMaxBytes = 1 << 20

var allowedExperienceTypes = []string{
	"fact", "procedure", "pitfall", "decision", "preference", "result", "note",
}

type proposalLedgerView struct {
	expID            string
	headSeq          int
	records          map[int]proposalLedgerEntry
	runs             map[string]int
	harnessHashes    map[string]string
	latestDesignated string
	researchers      map[string]Object
}

type proposalLedgerEntry struct {
	seq  int
	kind string
	hash string
	data Object
}

// IngestProposal reads workspace/proposal.json at the end of a developer
// session, validates each nominated item, persists accepted candidates, and
// records every invalid item as a proposal_refused ledger event rather than
// silently dropping it (docs/io-contract.md §4).
func (s *Session) IngestProposal(workspace, sessionID, sessionDir string) (Object, error) {
	if strings.TrimSpace(workspace) == "" {
		return nil, nil
	}
	proposalPath := filepath.Join(workspace, "proposal.json")
	info, err := os.Lstat(proposalPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	refuseEnvelope := func(reason string) (Object, error) {
		if info != nil && !info.IsDir() {
			_ = os.Remove(proposalPath)
		}
		ev := Object{
			"session": sessionID,
			"kind":    "proposal",
			"name":    "proposal.json",
			"reason":  reason,
		}
		if aerr := s.append(event{"proposal_refused", ev}); aerr != nil {
			return nil, aerr
		}
		return Object{"accepted": Object{}, "refused": []Object{ev}}, nil
	}
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return refuseEnvelope("proposal.json must be an ordinary file without links")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
		return refuseEnvelope("proposal.json must not have hard links")
	}
	if info.Size() > proposalMaxBytes {
		return refuseEnvelope("proposal.json exceeds 1 MiB limit")
	}
	f, err := os.OpenFile(proposalPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return refuseEnvelope("unable to open proposal.json")
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, proposalMaxBytes+1))
	_ = f.Close()
	if readErr != nil || len(raw) > proposalMaxBytes || !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return refuseEnvelope("proposal.json must be valid UTF-8 JSON up to 1 MiB")
	}
	sum := sha256.Sum256(raw)
	propHash := "sha256:" + hex.EncodeToString(sum[:])

	// Archive sanitized copy to sessionDir and consume workspace/proposal.json.
	if sessionDir != "" {
		_ = writeArchiveBytes(filepath.Join(sessionDir, "proposal.json"), []byte(scrubArchiveString(string(raw))))
	}
	_ = os.Remove(proposalPath)

	decoded, err := identity.Decode(raw)
	doc, ok := decoded.(Object)
	if err != nil || !ok {
		return refuseEnvelope("proposal.json must decode to a JSON object")
	}
	if sv, exists := doc["schema_version"]; exists {
		if n, ok := deliveryInt(sv); !ok || n != 1 {
			return refuseEnvelope("unsupported proposal schema_version (expected 1)")
		}
	}

	view, err := s.loadProposalLedgerView()
	if err != nil {
		return nil, err
	}

	var events []event
	refused := []Object{}
	addRefused := func(kind, name, reason string) {
		row := Object{"session": sessionID, "kind": kind, "name": name, "reason": reason}
		refused = append(refused, row)
		events = append(events, event{"proposal_refused", row})
	}
	accepted := Object{
		"nominated_harness": nil,
		"researcher":        nil,
		"skills":            []string{},
		"experience":        []string{},
		"negative_results":  0,
	}

	knownKeys := map[string]bool{
		"schema_version": true, "nominated_harness": true, "researcher_change": true,
		"skills": true, "experience": true, "negative_results": true,
	}
	unknownKeys := []string{}
	for k := range doc {
		if !knownKeys[k] {
			unknownKeys = append(unknownKeys, k)
		}
	}
	slices.Sort(unknownKeys)
	for _, k := range unknownKeys {
		addRefused("unknown_field", k, "unsupported field in proposal.json")
	}

	// 1. nominated_harness
	if rawNom, exists := doc["nominated_harness"]; exists && rawNom != nil {
		ver, ok := rawNom.(string)
		if !ok || !versionName.MatchString(ver) {
			addRefused("nominated_harness", fmt.Sprint(rawNom), "invalid harness version name")
		} else if err := s.verifyProposedHarness(view, ver); err != nil {
			addRefused("nominated_harness", ver, err.Error())
		} else {
			accepted["nominated_harness"] = ver
			if view.latestDesignated != ver {
				events = append(events, event{"delivery_designated", Object{
					"version": ver,
					"hash":    view.harnessHashes[ver],
					"source":  "proposal",
				}})
			}
		}
	}

	// 2. researcher_change
	if rawRes, exists := doc["researcher_change"]; exists && rawRes != nil {
		resObj, ok := rawRes.(Object)
		if !ok {
			addRefused("researcher_change", "researcher", "researcher_change must be an object")
		} else {
			meta, created, rerr := s.saveProposedResearcher(view, workspace, resObj)
			if rerr != nil {
				addRefused("researcher_change", "researcher", rerr.Error())
			} else {
				ver, _ := meta["version"].(string)
				accepted["researcher"] = ver
				if created {
					events = append(events, event{"researcher_saved", meta})
				}
			}
		}
	}

	// 3. skills
	if rawSkills, exists := doc["skills"]; exists && rawSkills != nil {
		list, ok := rawSkills.([]any)
		if !ok {
			addRefused("skill", "skills", "skills must be an array")
		} else {
			accSkills := []string{}
			for i, item := range list {
				obj, ok := item.(Object)
				if !ok {
					addRefused("skill", fmt.Sprintf("skills[%d]", i), "skill item must be an object")
					continue
				}
				label, _ := obj["name"].(string)
				if label == "" {
					label = fmt.Sprintf("skills[%d]", i)
				}
				entry, created, serr := s.saveProposedSkill(view, workspace, sessionID, obj)
				if serr != nil {
					addRefused("skill", label, serr.Error())
					continue
				}
				sName, _ := entry["name"].(string)
				accSkills = append(accSkills, sName)
				if created {
					events = append(events, event{"skill_saved", entry})
				}
			}
			accepted["skills"] = accSkills
		}
	}

	// 4. experience
	if rawExp, exists := doc["experience"]; exists && rawExp != nil {
		list, ok := rawExp.([]any)
		if !ok {
			addRefused("experience", "experience", "experience must be an array")
		} else {
			accExp := []string{}
			for i, item := range list {
				obj, ok := item.(Object)
				if !ok {
					addRefused("experience", fmt.Sprintf("experience[%d]", i), "experience item must be an object")
					continue
				}
				label, _ := obj["title"].(string)
				if label == "" {
					label = fmt.Sprintf("experience[%d]", i)
				}
				meta, created, eerr := s.saveProposedExperience(view, sessionID, obj)
				if eerr != nil {
					addRefused("experience", label, eerr.Error())
					continue
				}
				eVer, _ := meta["version"].(string)
				accExp = append(accExp, eVer)
				if created {
					events = append(events, event{"experience_saved", meta})
				}
			}
			accepted["experience"] = accExp
		}
	}

	// 5. negative_results
	if rawNeg, exists := doc["negative_results"]; exists && rawNeg != nil {
		list, ok := rawNeg.([]any)
		if !ok {
			addRefused("negative_result", "negative_results", "negative_results must be an array")
		} else {
			negCount := 0
			for i, item := range list {
				obj, ok := item.(Object)
				if !ok {
					addRefused("negative_result", fmt.Sprintf("negative_results[%d]", i), "negative_result must be an object")
					continue
				}
				row, nerr := validateNegativeResult(sessionID, obj)
				if nerr != nil {
					label, _ := obj["hypothesis"].(string)
					if label == "" {
						label = fmt.Sprintf("negative_results[%d]", i)
					}
					addRefused("negative_result", label, nerr.Error())
					continue
				}
				negCount++
				events = append(events, event{"negative_result_recorded", row})
			}
			accepted["negative_results"] = negCount
		}
	}

	summary := Object{
		"session":         sessionID,
		"proposal_sha256": propHash,
		"accepted":        accepted,
		"refused_count":   len(refused),
	}
	events = append(events, event{"proposal_ingested", summary})
	if err := s.append(events...); err != nil {
		return nil, err
	}
	return Object{"summary": summary, "refused": refused}, nil
}

func (s *Session) loadProposalLedgerView() (*proposalLedgerView, error) {
	v := &proposalLedgerView{
		records:       map[int]proposalLedgerEntry{},
		runs:          map[string]int{},
		harnessHashes: map[string]string{},
		researchers:   map[string]Object{},
		headSeq:       -1,
	}
	_, err := ledger.Read(s.Log, func(e ledger.Record) error {
		decoded, err := identity.Decode(e.Data)
		if err != nil {
			return err
		}
		data, ok := decoded.(Object)
		if !ok {
			return errors.New("invalid ledger payload")
		}
		v.headSeq = e.Seq
		v.records[e.Seq] = proposalLedgerEntry{seq: e.Seq, kind: e.Kind, hash: e.Hash, data: data}
		switch e.Kind {
		case "experiment_started":
			if exp, ok := data["experiment"].(Object); ok {
				if id, _ := exp["id"].(string); id != "" {
					v.expID = id
				}
			}
		case "harness_saved":
			if ver, _ := data["version"].(string); ver != "" {
				v.harnessHashes[ver], _ = data["hash"].(string)
			}
		case "delivery_designated":
			v.latestDesignated, _ = data["version"].(string)
		case "researcher_saved":
			if ver, _ := data["version"].(string); ver != "" {
				v.researchers[ver] = data
			}
		case "run_finished":
			if runID, _ := data["run"].(string); runID != "" {
				v.runs[runID] = e.Seq
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if v.expID == "" {
		v.expID = resolveArchiveExperimentID(s.State, nil, false)
	}
	return v, nil
}

func (s *Session) verifyProposedHarness(view *proposalLedgerView, ver string) error {
	wantHash := view.harnessHashes[ver]
	if len(wantHash) != 64 {
		return fmt.Errorf("unknown harness version %s", ver)
	}
	dir := filepath.Join(s.State, "harness/versions", ver)
	if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
		return errors.New("harness version directory missing or linked")
	}
	got, err := identity.Tree(dir)
	if err != nil || got != wantHash {
		return errors.New("stored harness version differs from recorded hash")
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "MANIFEST.md")); err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return errors.New("MANIFEST.md is missing or empty")
	}
	if s.Plan != nil && s.Plan.Scenario != nil {
		if info, err := os.Lstat(filepath.Join(dir, "start")); err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
			return errors.New("start is missing or not executable")
		}
	}
	return nil
}

func (s *Session) saveProposedResearcher(view *proposalLedgerView, workspace string, obj Object) (Object, bool, error) {
	for k := range obj {
		if k != "note" {
			return nil, false, fmt.Errorf("unexpected researcher_change field %q", k)
		}
	}
	note := ""
	if rawNote, exists := obj["note"]; exists && rawNote != nil {
		str, ok := rawNote.(string)
		if !ok {
			return nil, false, errors.New("researcher_change.note must be a string")
		}
		var err error
		note, err = validateProposalText("note", str, 2000, false)
		if err != nil {
			return nil, false, err
		}
	}
	draft := filepath.Join(workspace, "researcher")
	hash, _, err := researcherTree(draft)
	if err != nil {
		return nil, false, err
	}
	for _, meta := range view.researchers {
		if meta["hash"] == hash {
			if _, verr := verifyResearcher(s.State, meta); verr != nil {
				return nil, false, verr
			}
			return meta, false, nil
		}
	}
	parent, err := ensure(s.State, "researcher/versions")
	if err != nil {
		return nil, false, err
	}
	tmp, err := os.MkdirTemp(parent, ".incoming-")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(tmp)
	if err := os.CopyFS(tmp, os.DirFS(draft)); err != nil {
		return nil, false, err
	}
	if got, _, err := researcherTree(tmp); err != nil || got != hash {
		return nil, false, errors.New("researcher draft changed while saving")
	}
	var ver, dest string
	for n := 0; ; n++ {
		ver = fmt.Sprintf("r%d", n)
		dest = filepath.Join(parent, ver)
		if view.researchers[ver] != nil {
			continue
		}
		_, dErr := os.Lstat(dest)
		_, mErr := os.Lstat(dest + ".json")
		if errors.Is(dErr, os.ErrNotExist) && errors.Is(mErr, os.ErrNotExist) {
			break
		}
	}
	if err := os.Rename(tmp, dest); err != nil {
		return nil, false, err
	}
	if err := seal(dest); err != nil {
		return nil, false, err
	}
	meta := Object{"version": ver, "hash": hash, "created": time.Now().UTC().Format(stamp), "note": note}
	if err := store(dest+".json", meta); err != nil {
		return nil, false, err
	}
	if _, err := verifyResearcher(s.State, meta); err != nil {
		return nil, false, err
	}
	view.researchers[ver] = meta
	return meta, true, nil
}

func (s *Session) saveProposedSkill(view *proposalLedgerView, workspace, sessionID string, obj Object) (Object, bool, error) {
	name, _ := obj["name"].(string)
	if !skills.ValidName(name) {
		return nil, false, fmt.Errorf("invalid skill name %q", name)
	}
	relPath, _ := obj["path"].(string)
	cleanRel := filepath.FromSlash(strings.TrimSpace(relPath))
	if cleanRel == "" || !filepath.IsLocal(cleanRel) {
		return nil, false, errors.New("skill path must be a relative path inside workspace")
	}
	absWorkspace, err := skills.PathWithoutLinks(workspace)
	if err != nil {
		return nil, false, err
	}
	src := filepath.Join(absWorkspace, cleanRel)
	if !strings.HasPrefix(src, absWorkspace+string(filepath.Separator)) {
		return nil, false, errors.New("skill path escapes workspace")
	}
	desc := ""
	if rawDesc, ok := obj["description"].(string); ok {
		desc, err = validateProposalText("description", rawDesc, 1000, false)
		if err != nil {
			return nil, false, err
		}
	}
	deps := []string{}
	if rawDeps, exists := obj["dependencies"]; exists && rawDeps != nil {
		arr, ok := rawDeps.([]any)
		if !ok {
			return nil, false, errors.New("dependencies must be a string array")
		}
		for _, item := range arr {
			str, ok := item.(string)
			if !ok || strings.TrimSpace(str) == "" {
				return nil, false, errors.New("dependencies entries must be non-empty strings")
			}
			deps = append(deps, strings.TrimSpace(str))
		}
	}
	scope := Object{}
	if tt, exists := obj["task_type"]; exists && tt != nil {
		list, err := validateTaskTypes(tt)
		if err != nil {
			return nil, false, err
		}
		scope["task_type"] = list
	} else if scObj, ok := obj["scope"].(Object); ok {
		if tt, exists := scObj["task_type"]; exists {
			list, err := validateTaskTypes(tt)
			if err != nil {
				return nil, false, err
			}
			scope["task_type"] = list
		}
	}
	evList, _, err := verifyProposalEvidence(view, sessionID, obj["evidence"])
	if err != nil {
		return nil, false, err
	}
	origin := Object{"experiment": view.expID, "record": view.headSeq, "session": sessionID}
	return skills.Save(filepath.Join(s.State, "skills"), skills.SaveSpec{
		Name:         name,
		Description:  desc,
		SourceDir:    src,
		Origin:       origin,
		Dependencies: deps,
		Scope:        scope,
		Evidence:     evList,
	})
}

func (s *Session) saveProposedExperience(view *proposalLedgerView, sessionID string, obj Object) (Object, bool, error) {
	expType, _ := obj["experience_type"].(string)
	expType = strings.TrimSpace(expType)
	if expType == "" {
		expType = "note"
	}
	if !slices.Contains(allowedExperienceTypes, expType) {
		return nil, false, fmt.Errorf("unsupported experience_type %q", expType)
	}
	rawContent, _ := obj["content"].(string)
	content, err := validateProposalText("content", rawContent, 8000, true)
	if err != nil {
		return nil, false, err
	}
	rawTitle, _ := obj["title"].(string)
	title, err := validateProposalText("title", rawTitle, 120, false)
	if err != nil {
		return nil, false, err
	}
	if title == "" {
		title = experienceLimitRunes(experienceFirstLine(content), 120)
	}
	trigger, err := validateOptionalProposalString(obj, "trigger", 500)
	if err != nil {
		return nil, false, err
	}
	errSig, err := validateOptionalProposalString(obj, "error_signature", 300)
	if err != nil {
		return nil, false, err
	}
	resolution, err := validateOptionalProposalString(obj, "resolution", 2000)
	if err != nil {
		return nil, false, err
	}
	if expType == "pitfall" && (errSig == "" || resolution == "") {
		return nil, false, errors.New("pitfall experience requires error_signature and resolution")
	}
	steps := []string{}
	if rawSteps, exists := obj["steps"]; exists && rawSteps != nil {
		arr, ok := rawSteps.([]any)
		if !ok || len(arr) > 20 {
			return nil, false, errors.New("steps must be an array of up to 20 strings")
		}
		for _, it := range arr {
			st, ok := it.(string)
			if !ok {
				return nil, false, errors.New("each step must be a string")
			}
			clean, serr := validateProposalText("step", st, 500, true)
			if serr != nil {
				return nil, false, serr
			}
			steps = append(steps, clean)
		}
	}
	if expType == "procedure" && len(steps) == 0 {
		return nil, false, errors.New("procedure experience requires non-empty steps")
	}
	granularity, err := validateOptionalProposalString(obj, "granularity", 32)
	if err != nil {
		return nil, false, err
	}
	if granularity != "" && !slices.Contains([]string{"task", "step", "tool_call"}, granularity) {
		return nil, false, fmt.Errorf("invalid granularity %q", granularity)
	}
	var toolObj Object
	if rawTool, exists := obj["tool"]; exists && rawTool != nil {
		m, ok := rawTool.(Object)
		if !ok {
			return nil, false, errors.New("tool must be an object")
		}
		tName, terr := validateOptionalProposalString(m, "name", 120)
		if terr != nil || tName == "" {
			return nil, false, errors.New("tool.name must be a non-empty string")
		}
		toolObj = Object{"name": tName}
		for _, k := range []string{"operation", "version"} {
			if v, verr := validateOptionalProposalString(m, k, 120); verr != nil {
				return nil, false, verr
			} else if v != "" {
				toolObj[k] = v
			}
		}
	}
	if granularity == "tool_call" && toolObj == nil {
		return nil, false, errors.New("tool_call granularity requires tool.name")
	}
	taskTypes := []string{}
	if tt, exists := obj["task_type"]; exists && tt != nil {
		taskTypes, err = validateTaskTypes(tt)
		if err != nil {
			return nil, false, err
		}
	}
	tags := []string{}
	if rawTags, exists := obj["tags"]; exists && rawTags != nil {
		arr, ok := rawTags.([]any)
		if !ok || len(arr) > 16 {
			return nil, false, errors.New("tags must be an array of up to 16 strings")
		}
		for _, it := range arr {
			st, ok := it.(string)
			if !ok {
				return nil, false, errors.New("tag must be a string")
			}
			clean, terr := validateProposalText("tag", st, 32, true)
			if terr != nil {
				return nil, false, terr
			}
			tags = append(tags, clean)
		}
	}
	runID, err := validateOptionalProposalString(obj, "run_id", 64)
	if err != nil {
		return nil, false, err
	}
	if runID != "" {
		if _, ok := view.runs[runID]; !ok {
			return nil, false, fmt.Errorf("run_id %q does not match any finished run", runID)
		}
	}
	stepRef, err := validateOptionalProposalString(obj, "step_ref", 120)
	if err != nil {
		return nil, false, err
	}
	evList, hasExplicitEvidence, err := verifyProposalEvidence(view, sessionID, obj["evidence"])
	if err != nil {
		return nil, false, err
	}
	confidence := 0.3
	if hasExplicitEvidence {
		confidence = 0.6
	}

	parent, err := ensure(s.State, "knowledge/versions")
	if err != nil {
		return nil, false, err
	}
	tmp, err := os.MkdirTemp(parent, ".incoming-")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(tmp)
	guideBody := fmt.Sprintf("# Observation\n\n%s\n\n%s\n", title, content)
	if err := configfile.Create(filepath.Join(tmp, "GUIDE.md"), []byte(guideBody)); err != nil {
		return nil, false, err
	}
	hash, err := identity.Tree(tmp)
	if err != nil {
		return nil, false, err
	}
	// Check duplicate content tree hash in existing snapshots.
	for _, entry := range view.records {
		if entry.kind == "experience_saved" && entry.data["hash"] == hash {
			if _, verr := knowledge.Verify(s.State, entry.data); verr == nil {
				return entry.data, false, nil
			}
		}
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil, false, err
	}
	n := 0
	for _, e := range entries {
		id := strings.TrimSuffix(e.Name(), ".json")
		if strings.HasPrefix(id, "e") {
			if idx, aerr := strconv.Atoi(id[1:]); aerr == nil {
				n = max(n, idx+1)
			}
		}
	}
	ver := "e" + strconv.Itoa(n)
	dest := filepath.Join(parent, ver)
	if err := os.Rename(tmp, dest); err != nil {
		return nil, false, err
	}
	if err := seal(dest); err != nil {
		return nil, false, err
	}
	meta := Object{
		"version":         ver,
		"hash":            hash,
		"created":         time.Now().UTC().Format(stamp),
		"note":            content,
		"title":           title,
		"experience_type": expType,
		"confidence":      confidence,
	}
	if trigger != "" {
		meta["trigger"] = trigger
	}
	if errSig != "" {
		meta["error_signature"] = errSig
	}
	if resolution != "" {
		meta["resolution"] = resolution
	}
	if len(steps) > 0 {
		meta["steps"] = steps
	}
	if len(taskTypes) > 0 {
		meta["task_type"] = taskTypes
	}
	if len(tags) > 0 {
		meta["tags"] = tags
	}
	if granularity != "" {
		meta["granularity"] = granularity
	}
	if toolObj != nil {
		meta["tool"] = toolObj
	}
	if stepRef != "" {
		meta["step_ref"] = stepRef
	}
	if runID != "" {
		meta["run_id"] = runID
	}
	if aw, ok := obj["applies_when"].(Object); ok && len(aw) > 0 {
		meta["applies_when"] = scrubArchiveValue("", aw)
	}
	if len(evList) > 0 {
		evAny := make([]any, len(evList))
		for i, ev := range evList {
			evAny[i] = ev
		}
		meta["proposal_evidence"] = evAny
	}
	canonicalMeta, err := identity.Canonical(meta)
	if err != nil {
		return nil, false, err
	}
	decodedMeta, err := identity.Decode(canonicalMeta)
	if err != nil {
		return nil, false, err
	}
	meta = decodedMeta.(Object)
	if err := store(dest+".json", meta); err != nil {
		return nil, false, err
	}
	if _, err := knowledge.Verify(s.State, meta); err != nil {
		return nil, false, err
	}
	return meta, true, nil
}

func verifyProposalEvidence(view *proposalLedgerView, sessionID string, raw any) ([]skills.Object, bool, error) {
	if raw == nil {
		if view.headSeq >= 0 {
			head := view.records[view.headSeq]
			return []skills.Object{{
				"experiment": view.expID,
				"record":     view.headSeq,
				"hash":       archivePrefixHash(head.hash),
				"kind":       "session",
			}}, false, nil
		}
		return nil, false, nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, false, errors.New("evidence must be an array")
	}
	if len(arr) == 0 {
		if view.headSeq >= 0 {
			head := view.records[view.headSeq]
			return []skills.Object{{
				"experiment": view.expID,
				"record":     view.headSeq,
				"hash":       archivePrefixHash(head.hash),
				"kind":       "session",
			}}, false, nil
		}
		return nil, false, nil
	}
	if len(arr) > 20 {
		return nil, false, errors.New("evidence exceeds 20 entries")
	}
	out := make([]skills.Object, 0, len(arr))
	for _, item := range arr {
		m, ok := item.(Object)
		if !ok {
			return nil, false, errors.New("evidence item must be an object")
		}
		exp, _ := m["experiment"].(string)
		exp = strings.TrimSpace(exp)
		if exp == "" || exp == "self" {
			exp = view.expID
		}
		seq, hasSeq := deliveryInt(m["record"])
		runRef, _ := m["run"].(string)
		if !hasSeq && runRef != "" && exp == view.expID {
			if rSeq, found := view.runs[runRef]; found {
				seq, hasSeq = rSeq, true
			}
		}
		if !hasSeq || seq < 0 {
			return nil, false, errors.New("evidence item requires a non-negative record sequence")
		}
		givenHash, _ := m["hash"].(string)
		givenHash = archivePrefixHash(givenHash)
		if exp == view.expID {
			rec, exists := view.records[seq]
			if !exists {
				return nil, false, fmt.Errorf("evidence record %d does not exist in experiment ledger", seq)
			}
			recHash := archivePrefixHash(rec.hash)
			dataHash := archivePrefixHash(archiveString(rec.data, "hash"))
			harnessHash := archivePrefixHash(archiveString(rec.data, "harness_hash"))
			if givenHash == "" {
				if dataHash != "" {
					givenHash = dataHash
				} else if harnessHash != "" {
					givenHash = harnessHash
				} else {
					givenHash = recHash
				}
			} else if givenHash != recHash && givenHash != dataHash && givenHash != harnessHash {
				return nil, false, fmt.Errorf("evidence hash %s does not match ledger record %d", givenHash, seq)
			}
		} else if givenHash == "" {
			return nil, false, errors.New("external evidence requires hash")
		}
		row := skills.Object{
			"experiment": exp,
			"record":     seq,
			"hash":       givenHash,
		}
		if kind, _ := m["kind"].(string); strings.TrimSpace(kind) != "" {
			row["kind"] = strings.TrimSpace(kind)
		}
		if runRef != "" {
			row["run"] = runRef
		}
		if step, hasStep := deliveryInt(m["step"]); hasStep && step >= 0 {
			row["step"] = step
		}
		out = append(out, row)
	}
	return out, true, nil
}

func validateNegativeResult(sessionID string, obj Object) (Object, error) {
	rawHyp, _ := obj["hypothesis"].(string)
	hyp, err := validateProposalText("hypothesis", rawHyp, 2000, true)
	if err != nil {
		return nil, err
	}
	rawReason, _ := obj["reason"].(string)
	reason, err := validateProposalText("reason", rawReason, 2000, true)
	if err != nil {
		return nil, err
	}
	outcome, _ := obj["outcome"].(string)
	outcome = strings.TrimSpace(outcome)
	if outcome == "" {
		outcome = "rejected"
	}
	if !slices.Contains([]string{"rejected", "abandoned", "inconclusive"}, outcome) {
		return nil, fmt.Errorf("invalid negative_result outcome %q", outcome)
	}
	return Object{
		"session":    sessionID,
		"hypothesis": hyp,
		"outcome":    outcome,
		"reason":     reason,
	}, nil
}

func validateOptionalProposalString(obj Object, key string, limit int) (string, error) {
	raw, exists := obj[key]
	if !exists || raw == nil {
		return "", nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", key)
	}
	return validateProposalText(key, s, limit, false)
}

func validateProposalText(field, s string, limit int, required bool) (string, error) {
	if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return "", fmt.Errorf("%s must be valid UTF-8 without NUL bytes", field)
	}
	trimmed := strings.TrimSpace(s)
	if required && trimmed == "" {
		return "", fmt.Errorf("%s is required", field)
	}
	if utf8.RuneCountInString(trimmed) > limit {
		return "", fmt.Errorf("%s exceeds %d characters", field, limit)
	}
	if archiveSKPattern.MatchString(trimmed) || archiveBearerPattern.MatchString(trimmed) {
		return "", fmt.Errorf("%s contains an embedded secret token", field)
	}
	return trimmed, nil
}

func validateTaskTypes(raw any) ([]string, error) {
	arr, ok := raw.([]any)
	if !ok || len(arr) > 8 {
		return nil, errors.New("task_type must be an array of up to 8 strings")
	}
	out := make([]string, 0, len(arr))
	for _, it := range arr {
		s, ok := it.(string)
		if !ok {
			return nil, errors.New("task_type entry must be a string")
		}
		clean, err := validateProposalText("task_type", s, 64, true)
		if err != nil {
			return nil, err
		}
		out = append(out, clean)
	}
	return out, nil
}
