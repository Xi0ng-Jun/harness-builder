package experiment

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/trace"
)

const archiveInlineArtifactLimit = 64 * 1024

func archiveIsExamArea(area string) bool {
	return area == "exam" || strings.HasPrefix(area, "exam/") || strings.HasPrefix(area, "exams/")
}

func archiveRunIDForArea(area, runID string) string {
	if !archiveSafeID(runID) {
		return ""
	}
	switch {
	case area == "" || area == "dev":
		return runID
	case area == "delivery":
		return "delivery-" + runID
	case area == "compare":
		return "compare-" + runID
	default:
		clean := strings.NewReplacer("/", "-", "_", "-").Replace(area)
		if !archiveSafeID(clean) {
			return ""
		}
		return clean + "-" + runID
	}
}

func writeArchiveRuns(ctx *archiveContext, stage string, withArtifacts bool) (bool, error) {
	skippedExternal := false
	ledgerRuns := map[string]Object{}
	ledgerOrder := []string{}
	type ledgerKey struct{ area, runID string }
	ledgerKeys := map[string]ledgerKey{}
	for _, r := range ctx.records {
		if r.kind != "run_finished" && r.kind != "run_aborted" {
			continue
		}
		area, _ := r.data["area"].(string)
		pool, _ := r.data["pool"].(string)
		task, _ := r.data["task"].(string)
		if !ctx.opts.AuthorizedPrivate {
			if archiveIsExamArea(area) || pool == "exam" || ctx.reservedTasks[task] {
				continue
			}
			if area != "dev" && area != "delivery" && area != "compare" {
				continue
			}
		} else if area == "" {
			continue
		}
		runID, _ := r.data["run"].(string)
		if !archiveSafeID(runID) {
			continue
		}
		k := area + "\x00" + runID
		if _, seen := ledgerRuns[k]; !seen {
			ledgerOrder = append(ledgerOrder, k)
			ledgerKeys[k] = ledgerKey{area: area, runID: runID}
		}
		cp := cloneArchiveObject(r.data)
		if r.kind == "run_finished" {
			cp["_status"] = "finished"
		} else {
			cp["_status"] = "aborted"
		}
		cp["_seq"] = r.seq
		ledgerRuns[k] = cp
	}

	// Discover disk directories under state/{dev,delivery,compare}/runs (and exam/*/runs when authorized private).
	type runEntry struct {
		archiveID string
		area      string
		runID     string
		dir       string
		ledger    Object
	}
	entries := []runEntry{}
	seen := map[string]bool{}
	addDir := func(sub, area string) {
		base := filepath.Join(ctx.state, sub)
		items, err := os.ReadDir(base)
		if err != nil {
			return
		}
		sort.Slice(items, func(i, j int) bool { return items[i].Name() < items[j].Name() })
		for _, item := range items {
			name := item.Name()
			if !item.IsDir() || item.Type()&os.ModeSymlink != 0 || !strings.HasPrefix(name, "r") || !archiveSafeID(name) {
				continue
			}
			aid := archiveRunIDForArea(area, name)
			if aid == "" || seen[aid] {
				continue
			}
			rec := ledgerRuns[area+"\x00"+name]
			merged := mergeArchiveRunRecord(filepath.Join(base, name), rec)
			task, _ := merged["task"].(string)
			pool, _ := merged["pool"].(string)
			if !ctx.opts.AuthorizedPrivate && (archiveIsExamArea(area) || pool == "exam" || ctx.reservedTasks[task]) {
				continue
			}
			seen[aid] = true
			entries = append(entries, runEntry{
				archiveID: aid,
				area:      area,
				runID:     name,
				dir:       filepath.Join(base, name),
				ledger:    rec,
			})
		}
	}
	addDir("dev/runs", "dev")
	addDir("delivery/runs", "delivery")
	addDir("compare/runs", "compare")
	if ctx.opts.AuthorizedPrivate {
		if exams, err := os.ReadDir(filepath.Join(ctx.state, "exam")); err == nil {
			sort.Slice(exams, func(i, j int) bool { return exams[i].Name() < exams[j].Name() })
			for _, ex := range exams {
				if ex.IsDir() && ex.Type()&os.ModeSymlink == 0 && archiveSafeID(ex.Name()) {
					addDir(filepath.Join("exam", ex.Name(), "runs"), "exam/"+ex.Name())
				}
			}
		}
	}
	sort.Strings(ledgerOrder)
	for _, k := range ledgerOrder {
		lk := ledgerKeys[k]
		aid := archiveRunIDForArea(lk.area, lk.runID)
		if aid == "" || seen[aid] {
			continue
		}
		seen[aid] = true
		entries = append(entries, runEntry{
			archiveID: aid,
			area:      lk.area,
			runID:     lk.runID,
			dir:       "",
			ledger:    ledgerRuns[k],
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].archiveID < entries[j].archiveID })

	solverModel := archiveNestedString(ctx.scenarioCfg, "models", "solver")
	solverProduct := archiveSolverProduct(ctx.scenarioCfg)

	for _, e := range entries {
		runStage := filepath.Join(stage, "runs", e.archiveID)
		if err := os.MkdirAll(runStage, 0o700); err != nil {
			return skippedExternal, err
		}
		rec := mergeArchiveRunRecord(e.dir, e.ledger)
		task, _ := rec["task"].(string)
		version, _ := rec["version"].(string)
		hash := archivePrefixHash(archiveString(rec, "harness_hash"))
		pool, _ := rec["pool"].(string)
		status, _ := rec["_status"].(string)
		if status == "" {
			if rec["score_result"] != nil || rec["run_result"] != nil {
				status = "finished"
			} else {
				status = "unknown"
			}
		}
		model := solverModel
		if outMeta := readArchiveJSONFile(filepath.Join(e.dir, "out/meta.json")); outMeta != nil {
			if m, _ := outMeta["model"].(string); m != "" {
				model = m
			}
		}
		cfg := Object{
			"schema_version": 1,
			"run":            e.archiveID,
			"area":           e.area,
			"pool":           pool,
			"task":           task,
			"version":        version,
			"harness_hash":   hash,
			"model":          model,
			"run_seconds":    rec["run_seconds"],
			"model_allowed":  rec["model_allowed"],
			"shortened":      rec["shortened"],
		}
		if ss, ok := rec["solver_settings"].(Object); ok {
			cfg["solver_settings"] = ctx.scrubValue("", ss)
		}
		if err := writeArchiveJSON(filepath.Join(runStage, "config.json"), cfg); err != nil {
			return skippedExternal, err
		}
		lock := Object{
			"schema_version": 1,
			"kind":           "run_lock",
			"experiment":     ctx.experimentID,
			"run":            e.archiveID,
			"task":           task,
			"version":        version,
			"harness_hash":   hash,
		}
		if cond, _ := rec["condition_id"].(string); cond != "" {
			lock["condition_id"] = cond
		}
		for _, k := range []string{"run_uid", "submission_hash", "judge_hash", "grade_digest"} {
			if s := archiveString(rec, k); s != "" {
				lock[k] = s
			}
		}
		if err := writeArchiveJSON(filepath.Join(runStage, "lock.json"), lock); err != nil {
			return skippedExternal, err
		}

		var links Object
		if e.dir != "" {
			var bErr error
			links, bErr = writeArchiveBenchmarkRunFiles(ctx, stage, e.dir, runStage, e.archiveID, e.area, e.runID, task, rec, withArtifacts)
			if bErr != nil {
				return skippedExternal, bErr
			}
		}

		result := Object{
			"schema_version": 1,
			"run":            e.archiveID,
			"task":           task,
			"version":        version,
			"status":         status,
			"score":          rec["score"],
			"run_result":     ctx.scrubValue("", rec["run_result"]),
			"score_result":   ctx.scrubValue("", rec["score_result"]),
			"invalid":        ctx.scrubValue("", rec["invalid"]),
			"usage":          ctx.scrubValue("", rec["usage"]),
		}
		for _, k := range []string{"run_uid", "block_id", "comparison", "repeat", "arm", "pair_id", "submission_hash", "judge_hash", "grade_digest"} {
			if v, ok := rec[k]; ok && v != nil && v != "" {
				result[k] = v
			}
		}
		if len(links) > 0 {
			if seq, ok := rec["_seq"]; ok && seq != nil {
				links["ledger_seq"] = seq
			}
			result["links"] = links
		}
		if err := writeArchiveJSON(filepath.Join(runStage, "result.json"), result); err != nil {
			return skippedExternal, err
		}
		// Normalize trace.
		product, source := detectRunTraceSource(e.dir, solverProduct)
		header := map[string]any{"task": task, "version": version, "harness_hash": hash, "model": model}
		tail := map[string]any{"status": status}
		if rr, ok := rec["run_result"].(Object); ok && rr["seconds"] != nil {
			tail["seconds"] = rr["seconds"]
		}
		if _, err := trace.Normalize(trace.Options{
			Product: product,
			Source:  source,
			OutDir:  runStage,
			Header:  header,
			Tail:    tail,
		}); err != nil {
			return skippedExternal, err
		}
		if err := scrubNormalizedTraceStage(ctx, runStage); err != nil {
			return skippedExternal, err
		}
		// agent/ and verifier/ logs (never touch private-scoring/).
		if e.dir != "" {
			if err := copyArchiveRunLogs(ctx, e.dir, runStage); err != nil {
				return skippedExternal, err
			}
			skipped, err := writeArchiveRunArtifacts(ctx, e.dir, runStage, e.archiveID, withArtifacts)
			if err != nil {
				return skippedExternal, err
			}
			if skipped {
				skippedExternal = true
			}
		} else {
			if err := writeArchiveJSON(filepath.Join(runStage, "artifacts/manifest.json"), Object{"schema_version": 1, "artifacts": []any{}}); err != nil {
				return skippedExternal, err
			}
		}
	}
	return skippedExternal, nil
}

func mergeArchiveRunRecord(runDir string, ledgerRec Object) Object {
	out := Object{}
	if ledgerRec != nil {
		out = cloneArchiveObject(ledgerRec)
	}
	if runDir == "" {
		return out
	}
	if diskRec := readArchiveJSONFile(filepath.Join(runDir, "record.json")); diskRec != nil {
		for k, v := range diskRec {
			if _, exists := out[k]; !exists || out[k] == nil {
				out[k] = v
			}
		}
	}
	if rr := readArchiveJSONFile(filepath.Join(runDir, "run_result.json")); rr != nil && out["run_result"] == nil {
		out["run_result"] = rr
	}
	if u := readArchiveJSONFile(filepath.Join(runDir, "usage.json")); u != nil && out["usage"] == nil {
		out["usage"] = u
	}
	if out["score"] == nil {
		if sc := readArchiveJSONFile(filepath.Join(runDir, "score/score.json")); sc != nil {
			if val, ok := sc["score"]; ok {
				out["score"] = val
			}
		} else if ev := readArchiveJSONFile(filepath.Join(runDir, benchmark.GradeFile)); ev != nil {
			if ev["infra_ok"] == true && ev["grade_status"] == benchmark.GradeGraded && ev["validity"] == benchmark.ValidityValid && ev["raw_score"] != nil {
				out["score"] = ev["raw_score"]
			}
		}
	}
	return out
}

func detectRunTraceSource(runDir, fallbackProduct string) (string, string) {
	if runDir == "" {
		if fallbackProduct != "" {
			return fallbackProduct, ""
		}
		return "raw-only", ""
	}
	for _, probe := range []struct{ rel, product string }{
		{"out/claude-config", "claude-code"},
		{"out/codex-home", "codex"},
		{"out/dsh-home", "dsh"},
	} {
		p := filepath.Join(runDir, filepath.FromSlash(probe.rel))
		if info, err := os.Lstat(p); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			return probe.product, p
		}
	}
	outDir := filepath.Join(runDir, "out")
	if info, err := os.Lstat(outDir); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
		if fallbackProduct != "" {
			return fallbackProduct, outDir
		}
		return "raw-only", outDir
	}
	if fallbackProduct != "" {
		return fallbackProduct, ""
	}
	return "raw-only", ""
}

func copyArchiveRunLogs(ctx *archiveContext, runDir, runStage string) error {
	for _, name := range []string{"run.stdout", "run.stderr"} {
		src := filepath.Join(runDir, name)
		if err := archiveCopyScrubbedLogCtx(ctx, src, filepath.Join(runStage, "agent", name)); err != nil {
			return err
		}
	}
	if meta := readArchiveJSONFile(filepath.Join(runDir, "out/meta.json")); meta != nil {
		if err := writeArchiveJSON(filepath.Join(runStage, "agent/meta.json"), ctx.scrubValue("", meta)); err != nil {
			return err
		}
	}
	for _, name := range []string{"score.stdout", "score.stderr", "invalid.stdout", "invalid.stderr"} {
		if ctx.isBenchmark && !ctx.opts.AuthorizedPrivate && (name == "score.stdout" || name == "score.stderr") {
			continue
		}
		src := filepath.Join(runDir, name)
		if err := archiveCopyScrubbedLogCtx(ctx, src, filepath.Join(runStage, "verifier", name)); err != nil {
			return err
		}
	}
	if sc := readArchiveJSONFile(filepath.Join(runDir, "score/score.json")); sc != nil {
		if err := writeArchiveJSON(filepath.Join(runStage, "verifier/score.json"), ctx.scrubValue("", sc)); err != nil {
			return err
		}
	}
	return nil
}

func writeArchiveRunArtifacts(ctx *archiveContext, runDir, runStage, archiveID string, withArtifacts bool) (bool, error) {
	outDir := filepath.Join(runDir, "out")
	manifestArtifacts := []Object{}
	skippedExternal := false
	info, err := os.Lstat(outDir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false, writeArchiveJSON(filepath.Join(runStage, "artifacts/manifest.json"), Object{"schema_version": 1, "artifacts": manifestArtifacts})
	}
	type artifactItem struct {
		src, rel, hash, tier, mediaType string
		size                            int64
	}
	items := []artifactItem{}
	_ = filepath.WalkDir(outDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || path == outDir {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		rel, err := filepath.Rel(outDir, path)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			if name == ".git" || name == "__pycache__" || archiveExcludedName(name) ||
				relSlash == "claude-config" || relSlash == "codex-home" || relSlash == "dsh-home" ||
				(ctx.isBenchmark && relSlash == "submission") {
				return filepath.SkipDir
			}
			return nil
		}
		if relSlash == "meta.json" || archiveExcludedName(name) {
			return nil
		}
		fi, err := d.Info()
		if err != nil || !fi.Mode().IsRegular() {
			return nil
		}
		if stat, ok := fi.Sys().(*syscall.Stat_t); ok && stat.Nlink != 1 {
			return nil
		}
		raw, err := archiveReadRegular(path)
		if err != nil {
			return nil
		}
		if ctx.isBenchmark && !ctx.opts.AuthorizedPrivate && ctx.containsPublicForbiddenBytes(raw) {
			return nil
		}
		sum := sha256.Sum256(raw)
		tier := "external"
		if int64(len(raw)) <= archiveInlineArtifactLimit && utf8.Valid(raw) && bytes.IndexByte(raw, 0) < 0 {
			tier = "inline"
		}
		mediaType := archiveMediaType(name, tier == "inline")
		items = append(items, artifactItem{
			src:       path,
			rel:       relSlash,
			hash:      "sha256:" + hex.EncodeToString(sum[:]),
			tier:      tier,
			mediaType: mediaType,
			size:      int64(len(raw)),
		})
		return nil
	})
	sort.Slice(items, func(i, j int) bool { return items[i].rel < items[j].rel })
	for _, it := range items {
		manifestArtifacts = append(manifestArtifacts, Object{
			"path":       it.rel,
			"sha256":     it.hash,
			"bytes":      it.size,
			"tier":       it.tier,
			"producer":   "run:" + archiveID,
			"media_type": it.mediaType,
		})
		if it.tier == "inline" || withArtifacts {
			dst := filepath.Join(runStage, "artifacts", filepath.FromSlash(it.rel))
			if err := archiveCopyRegularFile(it.src, dst); err != nil {
				return skippedExternal, err
			}
		} else {
			skippedExternal = true
		}
	}
	err = writeArchiveJSON(filepath.Join(runStage, "artifacts/manifest.json"), Object{
		"schema_version": 1,
		"artifacts":      manifestArtifacts,
	})
	return skippedExternal, err
}

func archiveMediaType(name string, isText bool) string {
	ext := strings.ToLower(filepath.Ext(name))
	if ext != "" {
		if mt := mime.TypeByExtension(ext); mt != "" {
			if i := strings.IndexByte(mt, ';'); i > 0 {
				mt = strings.TrimSpace(mt[:i])
			}
			return mt
		}
	}
	switch ext {
	case ".json", ".jsonl", ".ndjson":
		return "application/json"
	case ".md", ".txt", ".sp", ".cir", ".net", ".log", ".csv", ".py", ".sh", ".mjs", ".js":
		return "text/plain"
	}
	if isText {
		return "text/plain"
	}
	return "application/octet-stream"
}

func writeArchiveSessions(ctx *archiveContext, stage string) error {
	ledgerStart := map[string]Object{}
	ledgerFinish := map[string]Object{}
	order := []string{}
	seen := map[string]bool{}
	for _, r := range ctx.records {
		sid, _ := r.data["session"].(string)
		if !archiveSafeID(sid) {
			continue
		}
		switch r.kind {
		case "dev_session_started":
			if !seen[sid] {
				seen[sid] = true
				order = append(order, sid)
			}
			ledgerStart[sid] = r.data
		case "dev_session_finished":
			if !seen[sid] {
				seen[sid] = true
				order = append(order, sid)
			}
			ledgerFinish[sid] = r.data
		}
	}
	base := filepath.Join(ctx.state, "sessions")
	diskDirs := map[string]string{}
	if items, err := os.ReadDir(base); err == nil {
		sort.Slice(items, func(i, j int) bool { return items[i].Name() < items[j].Name() })
		for _, item := range items {
			name := item.Name()
			if !item.IsDir() || item.Type()&os.ModeSymlink != 0 || !strings.HasPrefix(name, "s") || !archiveSafeID(name) {
				continue
			}
			if !seen[name] {
				seen[name] = true
				order = append(order, name)
			}
			diskDirs[name] = filepath.Join(base, name)
		}
	}
	sort.Strings(order)
	devModel := archiveNestedString(ctx.scenarioCfg, "models", "developer")
	devProduct := archiveDeveloperProduct(ctx.scenarioCfg)

	for _, sid := range order {
		sDir := diskDirs[sid]
		sStage := filepath.Join(stage, "sessions", sid)
		if err := os.MkdirAll(sStage, 0o700); err != nil {
			return err
		}
		rec := Object{"session": sid}
		if start := ledgerStart[sid]; start != nil {
			for k, v := range start {
				rec[k] = v
			}
		}
		if finish := ledgerFinish[sid]; finish != nil {
			for k, v := range finish {
				rec[k] = v
			}
		}
		if sDir != "" {
			if diskRec := readArchiveJSONFile(filepath.Join(sDir, "record.json")); diskRec != nil {
				for k, v := range diskRec {
					rec[k] = v
				}
			}
			_ = archiveCopyScrubbedLogCtx(ctx, filepath.Join(sDir, "proposal.json"), filepath.Join(sStage, "proposal.json"))
		}
		cleaned := ctx.scrubValue("", rec)
		if err := writeArchiveJSON(filepath.Join(sStage, "record.json"), cleaned); err != nil {
			return err
		}
		product, source := detectSessionTraceSource(sDir, devProduct)
		header := map[string]any{"session": sid, "model": devModel}
		if rVer, _ := rec["researcher"].(string); rVer != "" {
			header["researcher"] = rVer
		}
		status := "finished"
		if ar, ok := rec["agent_result"].(Object); ok {
			if ar["timed_out"] == true {
				status = "timed_out"
			} else if ec, ok := deliveryInt(ar["exit_code"]); ok && ec != 0 {
				status = "failed"
			}
		} else if ledgerFinish[sid] == nil {
			status = "unfinished"
		}
		tail := map[string]any{"status": status}
		if rec["seconds"] != nil {
			tail["seconds"] = rec["seconds"]
		}
		if _, err := trace.Normalize(trace.Options{
			Product: product,
			Source:  source,
			OutDir:  sStage,
			Header:  header,
			Tail:    tail,
		}); err != nil {
			return err
		}
		if err := scrubNormalizedTraceStage(ctx, sStage); err != nil {
			return err
		}
	}
	return nil
}

func detectSessionTraceSource(sessionDir, fallbackProduct string) (string, string) {
	if sessionDir == "" {
		if fallbackProduct != "" {
			return fallbackProduct, ""
		}
		return "raw-only", ""
	}
	isDir := func(p string) bool {
		info, err := os.Lstat(p)
		return err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
	}
	for _, probe := range []struct{ rel, product string }{
		{"home/.claude", "claude-code"},
		{"claude-config", "claude-code"},
		{"home/.codex", "codex"},
		{"codex-home", "codex"},
		{"home/.dsh", "dsh"},
		{"home/.local/share/dsh", "dsh"},
		{"dsh-home", "dsh"},
	} {
		p := filepath.Join(sessionDir, filepath.FromSlash(probe.rel))
		if isDir(p) {
			return probe.product, p
		}
	}
	// internal/trace/portable.go checks "/ops/requests/" and "/ops/responses/"
	// in the path relative to Source, so pass sessionDir rather than ops/.
	if isDir(filepath.Join(sessionDir, "ops")) {
		return "portable", sessionDir
	}
	home := filepath.Join(sessionDir, "home")
	if isDir(home) {
		if fallbackProduct != "" {
			return fallbackProduct, home
		}
		return "raw-only", home
	}
	if fallbackProduct != "" {
		return fallbackProduct, sessionDir
	}
	return "raw-only", sessionDir
}

func archiveReadRegular(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular file")
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink != 1 {
		return nil, errors.New("expected a regular file without hardlinks")
	}
	return io.ReadAll(f)
}

func archiveCopyRegularFile(src, dst string) error {
	raw, err := archiveReadRegular(src)
	if err != nil {
		return err
	}
	return writeArchiveBytes(dst, raw)
}

func archiveCopyRegularFileIfExists(src, dst string) error {
	info, err := os.Lstat(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink != 1 {
		return nil
	}
	return archiveCopyRegularFile(src, dst)
}

func archiveCopyScrubbedLog(src, dst string) error {
	info, err := os.Lstat(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink != 1 {
		return nil
	}
	raw, err := archiveReadRegular(src)
	if err != nil {
		return err
	}
	if utf8.Valid(raw) {
		raw = []byte(scrubArchiveString(string(raw)))
	}
	return writeArchiveBytes(dst, raw)
}

func archiveCopySafeTree(src, dst string) error {
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == src {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if name == ".git" || name == "__pycache__" || archiveExcludedName(name) {
				return filepath.SkipDir
			}
			rel, err := filepath.Rel(src, path)
			if err != nil {
				return err
			}
			return os.MkdirAll(filepath.Join(dst, rel), 0o700)
		}
		if archiveExcludedName(name) {
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink != 1 {
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		return archiveCopyRegularFile(path, filepath.Join(dst, rel))
	})
}

func writeArchiveBytes(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func writeArchiveJSON(path string, value any) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return writeArchiveBytes(path, append(raw, '\n'))
}

func readArchiveJSONFile(path string) Object {
	raw, err := archiveReadRegular(path)
	if err != nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj Object
	if err := dec.Decode(&obj); err != nil {
		return nil
	}
	return obj
}

func archiveString(obj Object, key string) string {
	if obj == nil {
		return ""
	}
	s, _ := obj[key].(string)
	return s
}

func archiveNestedString(obj Object, k1, k2 string) string {
	if obj == nil {
		return ""
	}
	nested, _ := obj[k1].(Object)
	if nested == nil {
		return ""
	}
	s, _ := nested[k2].(string)
	return s
}

func archiveSolverProduct(cfg Object) string {
	if cfg == nil {
		return ""
	}
	if p := archiveNestedString(cfg, "agent", "product"); p != "" {
		return p
	}
	if p := archiveNestedString(cfg, "solver", "product"); p != "" {
		return p
	}
	return archiveString(cfg, "solver_product")
}

func archiveDeveloperProduct(cfg Object) string {
	if cfg == nil {
		return ""
	}
	if p := archiveNestedString(cfg, "developer", "product"); p != "" {
		return p
	}
	return archiveString(cfg, "developer_product")
}

func archiveCopyScrubbedLogCtx(ctx *archiveContext, src, dst string) error {
	info, err := os.Lstat(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink != 1 {
		return nil
	}
	raw, err := archiveReadRegular(src)
	if err != nil {
		return err
	}
	if utf8.Valid(raw) {
		raw = []byte(ctx.scrubPublicText(string(raw)))
	}
	return writeArchiveBytes(dst, raw)
}

func scrubPublicExecutionDoc(ctx *archiveContext, execDoc Object) Object {
	cleaned, _ := ctx.scrubValue("", execDoc).(Object)
	if cleaned == nil {
		return nil
	}
	if spec, ok := cleaned["spec"].(Object); ok {
		if wd, _ := spec["WorkDir"].(string); wd != "" && wd != "/work" {
			spec["WorkDir"] = "[REDACTED_HOST_PATH]"
		}
		if mounts, ok := spec["Mounts"].([]any); ok {
			sanitized := make([]any, 0, len(mounts))
			for _, m := range mounts {
				if mo, isObj := m.(Object); isObj {
					cp := cloneArchiveObject(mo)
					cp["Source"] = "[REDACTED_HOST_PATH]"
					sanitized = append(sanitized, cp)
				}
			}
			spec["Mounts"] = sanitized
		}
	}
	return cleaned
}

func copyImmutableSubmissionTree(src, dst string) error {
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == src {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errors.New("unexpected symlink in frozen submission")
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return errors.New("unexpected special file in frozen submission")
		}
		raw, err := archiveReadRegular(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		mode := os.FileMode(0o600)
		if info.Mode().Perm()&0o111 != 0 {
			mode = 0o700
		}
		return os.WriteFile(target, raw, mode)
	})
}

func copyPublicSubmissionContent(ctx *archiveContext, srcContent, dstContent string, subManifest Object, withArtifacts bool) error {
	info, err := os.Lstat(srcContent)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	var totalBytes int64
	if bNum, ok := subManifest["bytes"].(json.Number); ok {
		totalBytes, _ = bNum.Int64()
	} else if bf, ok := subManifest["bytes"].(float64); ok {
		totalBytes = int64(bf)
	}
	if !withArtifacts && totalBytes > archiveInlineArtifactLimit {
		return nil
	}
	return filepath.WalkDir(srcContent, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || path == srcContent {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if name == ".git" || name == "__pycache__" || archiveExcludedName(name) {
				return filepath.SkipDir
			}
			return nil
		}
		if archiveExcludedName(name) {
			return nil
		}
		fi, err := d.Info()
		if err != nil || !fi.Mode().IsRegular() {
			return nil
		}
		raw, err := archiveReadRegular(path)
		if err != nil || ctx.containsPublicForbiddenBytes(raw) {
			return nil
		}
		if !withArtifacts && (int64(len(raw)) > archiveInlineArtifactLimit || !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0) {
			return nil
		}
		rel, err := filepath.Rel(srcContent, path)
		if err != nil {
			return nil
		}
		target := filepath.Join(dstContent, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		mode := os.FileMode(0o600)
		if fi.Mode().Perm()&0o111 != 0 {
			mode = 0o700
		}
		return os.WriteFile(target, raw, mode)
	})
}

func writeArchiveBenchmarkRunFiles(ctx *archiveContext, stage, runDir, runStage, archiveID, area, runID, task string, rec Object, withArtifacts bool) (Object, error) {
	links := Object{}
	if execDoc := readArchiveJSONFile(filepath.Join(runDir, "execution.json")); execDoc != nil {
		outExec := execDoc
		if !ctx.opts.AuthorizedPrivate {
			outExec = scrubPublicExecutionDoc(ctx, execDoc)
		}
		if err := writeArchiveJSON(filepath.Join(runStage, "execution.json"), outExec); err != nil {
			return nil, err
		}
		links["execution"] = "execution.json"
	}

	if usageDoc := readArchiveJSONFile(filepath.Join(runDir, "usage.json")); usageDoc != nil {
		if err := writeArchiveJSON(filepath.Join(runStage, "usage.json"), ctx.scrubValue("", usageDoc)); err != nil {
			return nil, err
		}
		links["usage_receipt"] = "usage.json"
	}

	subDir := filepath.Join(runDir, "submission")
	subManifestPath := filepath.Join(subDir, benchmark.SubmissionManifestFile)
	hasSub := false
	if subDoc := readArchiveJSONFile(subManifestPath); subDoc != nil {
		hasSub = true
		links["submission_manifest"] = "submission/manifest.json"
		if ctx.opts.AuthorizedPrivate {
			if err := copyImmutableSubmissionTree(subDir, filepath.Join(runStage, "submission")); err != nil {
				return nil, err
			}
			if err := os.MkdirAll(filepath.Join(runStage, "submission/content"), 0o700); err != nil {
				return nil, err
			}
			stateMirrorSub := filepath.Join(stage, filepath.FromSlash(area), "runs", runID, "submission")
			if err := copyImmutableSubmissionTree(subDir, stateMirrorSub); err != nil {
				return nil, err
			}
			if err := os.MkdirAll(filepath.Join(stateMirrorSub, "content"), 0o700); err != nil {
				return nil, err
			}
		} else {
			if err := writeArchiveJSON(filepath.Join(runStage, "submission/manifest.json"), ctx.scrubValue("", subDoc)); err != nil {
				return nil, err
			}
			if err := copyPublicSubmissionContent(ctx, filepath.Join(subDir, "content"), filepath.Join(runStage, "submission/content"), subDoc, withArtifacts); err != nil {
				return nil, err
			}
		}
	}

	gradePath := filepath.Join(runDir, benchmark.GradeFile)
	var gradeDoc Object
	if gradeDoc = readArchiveJSONFile(gradePath); gradeDoc != nil {
		links["grade_evidence"] = benchmark.GradeFile
		if ctx.opts.AuthorizedPrivate {
			if err := archiveCopyRegularFile(gradePath, filepath.Join(runStage, benchmark.GradeFile)); err != nil {
				return nil, err
			}
			stateMirrorGrade := filepath.Join(stage, filepath.FromSlash(area), "runs", runID, benchmark.GradeFile)
			if err := archiveCopyRegularFile(gradePath, stateMirrorGrade); err != nil {
				return nil, err
			}
			if info, err := os.Lstat(filepath.Join(runDir, "score/output")); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
				if err := archiveCopySafeTree(filepath.Join(runDir, "score/output"), filepath.Join(runStage, "score/output")); err != nil {
					return nil, err
				}
			}
		} else {
			cleanedGrade := scrubPublicGradeDoc(ctx, gradeDoc)
			if err := writeArchiveJSON(filepath.Join(runStage, benchmark.GradeFile), cleanedGrade); err != nil {
				return nil, err
			}
		}
	}

	if ctx.opts.AuthorizedPrivate && ctx.isBenchmark && hasSub && task != "" {
		uid := archiveString(rec, "run_uid")
		if uid == "" {
			uid = area + "/runs/" + runID
		}
		arm := archiveString(rec, "arm")
		if arm == "" {
			arm = archiveString(rec, "version")
		}
		if arm == "" {
			arm = "default"
		}
		sp := benchmark.SplitPractice
		if ctx.reservedTasks[task] {
			sp = benchmark.SplitReserved
		}
		pool := archiveString(rec, "pool")
		isPriv := sp == benchmark.SplitReserved || archiveIsExamArea(area) || pool == "exam"
		if isPriv {
			ctx.hasPrivateExamRuns = true
		}
		entry := Object{
			"run_uid":           uid,
			"task_id":           task,
			"submission_dir":    filepath.ToSlash(filepath.Join("..", "runs", archiveID, "submission")),
			"arm":               arm,
			"split":             sp,
			"practice_feedback": area == "dev" && (pool == "dev" || pool == "baseline"),
		}
		if gradeDoc != nil {
			if gradeDoc["raw_score"] != nil {
				entry["old_score"] = gradeDoc["raw_score"]
			}
			if v := archiveString(gradeDoc, "validity"); v != "" {
				entry["old_validity"] = v
			}
			if jh := archiveString(gradeDoc, "judge_hash"); jh != "" {
				entry["old_judge_hash"] = jh
			}
		}
		if !isPriv {
			ctx.rescoreEntries = append(ctx.rescoreEntries, entry)
		}
		ctx.allRescoreEntries = append(ctx.allRescoreEntries, entry)
	}
	return links, nil
}

func scrubPublicGradeDoc(ctx *archiveContext, gradeDoc Object) Object {
	if gradeDoc == nil {
		return nil
	}
	cp := cloneArchiveObject(gradeDoc)
	cp["pack_id"] = ""
	delete(cp, "infra")
	delete(cp, "execution")
	if reason := strings.TrimSpace(archiveString(cp, "reason")); reason != "" {
		switch reason {
		case "MAX_BYTES", "MAX_FILES":
		default:
			cp["reason"] = "[REDACTED]"
		}
	}
	cleaned, _ := ctx.scrubValue("", cp).(Object)
	return cleaned
}

func scrubNormalizedTraceStage(ctx *archiveContext, stageDir string) error {
	for _, target := range []string{filepath.Join(stageDir, "trace.jsonl"), filepath.Join(stageDir, "raw")} {
		info, err := os.Lstat(target)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			raw, rErr := archiveReadRegular(target)
			if rErr == nil && utf8.Valid(raw) {
				_ = os.WriteFile(target, []byte(ctx.scrubPublicText(string(raw))), 0o600)
			}
			continue
		}
		err = filepath.WalkDir(target, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || path == target {
				return walkErr
			}
			if d.IsDir() {
				if archiveExcludedName(d.Name()) {
					_ = os.RemoveAll(path)
					return filepath.SkipDir
				}
				return nil
			}
			if archiveExcludedName(d.Name()) {
				return os.Remove(path)
			}
			raw, rErr := archiveReadRegular(path)
			if rErr != nil {
				return nil
			}
			if utf8.Valid(raw) && bytes.IndexByte(raw, 0) < 0 {
				return os.WriteFile(path, []byte(ctx.scrubPublicText(string(raw))), 0o600)
			}
			if ctx != nil && ctx.isBenchmark && !ctx.opts.AuthorizedPrivate && ctx.containsPublicForbiddenBytes(raw) {
				return os.Remove(path)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
