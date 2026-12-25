package trace

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Options selects the product logs to normalize and the destination archive
// fragments.
type Options struct {
	Product   string
	Source    string
	OutDir    string
	Header    map[string]any
	Tail      map[string]any
	MaxOutput int
}

// Result reports what Normalize produced.
type Result struct {
	Format   string
	RawOnly  bool
	Events   int
	RawFiles int
}

const (
	defaultMaxOutput = 4096
	schemaVersion    = 1
)

// ProductFormat maps an HB product name to the trace adapter format. Unknown
// products map to "raw-only".
func ProductFormat(product string) string {
	switch strings.ToLower(strings.TrimSpace(product)) {
	case "claude-code":
		return "claude-code"
	case "codex":
		return "codex"
	case "dsh":
		return "dsh"
	case "portable":
		return "portable"
	default:
		return "raw-only"
	}
}

// rawFile is one transcript file discovered below Options.Source.
type rawFile struct {
	path string // readable source path
	rel  string // slash-separated path relative to Source (for copying/order)
	base string // base filename
}

// Normalize writes OutDir/trace.jsonl and copies raw transcript files below
// OutDir/raw. Source is only read, never modified. A missing or empty Source
// still produces a valid raw-only trace.jsonl and returns no error.
func Normalize(opts Options) (Result, error) {
	if strings.TrimSpace(opts.OutDir) == "" {
		return Result{}, errors.New("trace: OutDir is required")
	}
	outDir := opts.OutDir
	if err := os.MkdirAll(filepath.Join(outDir, "raw"), 0o755); err != nil {
		return Result{}, fmt.Errorf("trace: create output directory: %w", err)
	}

	product := strings.ToLower(strings.TrimSpace(opts.Product))
	format := ProductFormat(product)
	files := collectRawFiles(opts.Source, product)
	copied, err := copyRawFiles(files, outDir)
	if err != nil {
		return Result{}, err
	}

	now := time.Now().UTC()
	tracePath := filepath.Join(outDir, "trace.jsonl")
	if format == "raw-only" {
		if err := writeRawOnly(tracePath, opts.Source); err != nil {
			return Result{}, err
		}
		return Result{Format: "raw-only", RawOnly: true, Events: 1, RawFiles: copied}, nil
	}

	b := newBuilder(outDir, opts.MaxOutput, copied)
	parsed := runAdapter(format, b, files)
	if b.err != nil {
		return Result{}, b.err
	}
	if !parsed || len(b.events) == 0 {
		if err := writeRawOnly(tracePath, opts.Source); err != nil {
			return Result{}, err
		}
		return Result{Format: "raw-only", RawOnly: true, Events: 1, RawFiles: b.rawFiles}, nil
	}

	events := b.finalized(opts.Header, opts.Tail, now)
	if err := writeEvents(tracePath, events); err != nil {
		return Result{}, err
	}
	return Result{Format: format, RawOnly: false, Events: len(events), RawFiles: b.rawFiles}, nil
}

// traceMeta is written as the sole line of a raw-only trace.jsonl.
type traceMeta struct {
	SchemaVersion int    `json:"schema_version"`
	Event         string `json:"event"`
	Format        string `json:"format"`
	Source        string `json:"source"`
}

func writeRawOnly(path, source string) error {
	meta := traceMeta{SchemaVersion: schemaVersion, Event: "trace_meta", Format: "raw-only", Source: scrubString(source)}
	raw, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("trace: encode trace_meta: %w", err)
	}
	raw = append(raw, '\n')
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		return fmt.Errorf("trace: write trace.jsonl: %w", err)
	}
	return nil
}

func writeEvents(path string, events []map[string]any) error {
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("trace: create trace.jsonl: %w", err)
	}
	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	var writeErr error
	for _, ev := range events {
		if err := enc.Encode(ev); err != nil {
			writeErr = fmt.Errorf("trace: encode trace event: %w", err)
			break
		}
	}
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return fmt.Errorf("trace: close trace.jsonl: %w", closeErr)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Raw transcript discovery and copying

var excludedDirNames = map[string]bool{
	".git": true, "node_modules": true, "__pycache__": true, ".tmp": true,
	"plugins": true, "skills": true, "cache": true, "downloads": true,
	"backups": true, "file-history": true, "paste-cache": true,
	"shell-snapshots": true, "debug": true, "ide": true, "daemon": true,
	"remote": true, "jobs": true, "storages": true, "dsh-market": true,
}

// excludedDirName also rejects credential/config directories wherever they
// appear under a product home (e.g. auth/, credentials/, .ssh/).
func excludedDirName(name string) bool {
	lower := strings.ToLower(name)
	if excludedDirNames[lower] {
		return true
	}
	trimmed := strings.TrimLeft(lower, ".")
	if excludedDirNames[trimmed] {
		return true
	}
	for _, prefix := range []string{"auth", "oauth", "credential", "secret", "token", "keychain", "config", "creds", "keys", "ssh"} {
		if trimmed == prefix || strings.HasPrefix(trimmed, prefix+"-") || strings.HasPrefix(trimmed, prefix+"_") {
			return true
		}
	}
	return false
}

func collectRawFiles(source, product string) []rawFile {
	if strings.TrimSpace(source) == "" {
		return nil
	}
	info, err := os.Lstat(source)
	if err != nil {
		return nil // missing/unreadable source is not an error: raw-only
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if info.Mode().IsRegular() {
		rel := filepath.ToSlash(filepath.Base(source))
		if rawAllowed(rel, filepath.Base(source), product) {
			return []rawFile{{path: source, rel: rel, base: filepath.Base(source)}}
		}
		return nil
	}
	if !info.IsDir() {
		return nil // special file
	}

	var files []rawFile
	_ = filepath.WalkDir(source, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if path == source {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if excludedDirName(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			// Hidden files include product config/auth state and atomic temp
			// files; none are session transcripts.
			return nil
		}
		// Guard against FIFOs, devices and other special files even when the
		// DirEntry reports an unknown type.
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if rawAllowed(rel, d.Name(), product) {
			files = append(files, rawFile{path: path, rel: rel, base: d.Name()})
		}
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].rel < files[j].rel })
	return files
}

func portableOpsJSON(rel string) bool {
	lower := strings.ToLower("/" + rel + "/")
	return strings.HasSuffix(strings.ToLower(rel), ".json") &&
		(strings.Contains(lower, "/ops/requests/") || strings.Contains(lower, "/ops/responses/"))
}

// rawAllowed accepts only session/transcript/log files. Config, auth and
// credential names are rejected even if their extension would otherwise pass.
func rawAllowed(rel, base, product string) bool {
	if excludedName(base) {
		return false
	}
	lower := strings.ToLower(base)
	switch {
	case strings.HasSuffix(lower, ".jsonl"),
		strings.HasSuffix(lower, ".ndjson"),
		strings.HasSuffix(lower, ".jsonl.zstd"),
		strings.HasSuffix(lower, ".jsonl.zst"),
		strings.HasSuffix(lower, ".log"),
		strings.HasSuffix(lower, ".stdout"),
		strings.HasSuffix(lower, ".stderr"),
		lower == "stdout",
		lower == "stderr",
		lower == "transcript":
		return true
	}
	if strings.HasSuffix(lower, ".txt") {
		for _, prefix := range []string{"transcript", "session", "agent", "run", "product"} {
			if strings.HasPrefix(lower, prefix) || strings.Contains(lower, prefix) {
				return true
			}
		}
	}
	if product == "portable" && portableOpsJSON(rel) {
		return true
	}
	return false
}

func excludedName(base string) bool {
	lower := strings.ToLower(base)
	if lower == ".env" || strings.HasPrefix(lower, ".env.") || strings.HasSuffix(lower, ".env") {
		return true
	}
	trimmed := strings.TrimLeft(lower, ".")
	if strings.HasPrefix(trimmed, "auth") || strings.HasPrefix(trimmed, "settings") || strings.HasPrefix(trimmed, "credentials") ||
		strings.HasPrefix(trimmed, "config") || strings.HasPrefix(trimmed, "oauth") {
		return true
	}
	for _, needle := range []string{"credential", "token", "secret", "password", "passwd", "apikey", "api_key", "api-key", "cookie", "private_key", "private-key", "oauth", "authorization"} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	stem := trimmed
	if i := strings.LastIndexByte(stem, '.'); i > 0 {
		stem = stem[:i]
	}
	for _, tok := range strings.FieldsFunc(stem, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	}) {
		switch tok {
		case "auth", "auths", "oauth", "oauth2", "credential", "credentials", "secret", "secrets",
			"token", "tokens", "password", "passwd", "settings", "config", "env", "apikey", "authorization":
			return true
		}
	}
	return false
}

func copyRawFiles(files []rawFile, outDir string) (int, error) {
	rawDir := filepath.Join(outDir, "raw")
	seen := map[string]bool{}
	copied := 0
	for _, f := range files {
		rel := sanitizeRel(f.rel)
		// Keep raw/tool reserved for full tool outputs.
		if rel == "tool" || strings.HasPrefix(rel, "tool/") {
			rel = "transcript-" + rel
		}
		rel = uniqueRawRel(rel, seen)
		seen[rel] = true

		info, err := os.Lstat(f.path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		src, err := os.Open(f.path)
		if err != nil {
			continue
		}
		target := filepath.Join(rawDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			src.Close()
			return copied, fmt.Errorf("trace: create raw directory: %w", err)
		}
		dst, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			src.Close()
			return copied, fmt.Errorf("trace: create raw file: %w", err)
		}
		_, copyErr := io.Copy(dst, src)
		closeDst := dst.Close()
		closeSrc := src.Close()
		if copyErr != nil {
			_ = os.Remove(target)
			return copied, fmt.Errorf("trace: copy raw file %s: %w", f.rel, copyErr)
		}
		if closeDst != nil || closeSrc != nil {
			return copied, fmt.Errorf("trace: close raw file %s: %w", f.rel, errors.Join(closeDst, closeSrc))
		}
		copied++
	}
	return copied, nil
}

func uniqueRawRel(rel string, seen map[string]bool) string {
	if !seen[rel] {
		return rel
	}
	ext := filepath.Ext(rel)
	stem := strings.TrimSuffix(rel, ext)
	for n := 2; ; n++ {
		candidate := fmt.Sprintf("%s-%d%s", stem, n, ext)
		if !seen[candidate] {
			return candidate
		}
	}
}

func sanitizeRel(rel string) string {
	rel = filepath.ToSlash(rel)
	parts := strings.Split(rel, "/")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		out = append(out, sanitizeSegment(p))
	}
	if len(out) == 0 {
		return "_"
	}
	return strings.Join(out, "/")
}

func sanitizeSegment(s string) string {
	if s == "" || s == "." || s == ".." {
		return "_"
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	for strings.Contains(out, "..") {
		out = strings.ReplaceAll(out, "..", "_")
	}
	if out == "" || out == "." {
		out = "_"
	}
	if len(out) > 120 {
		ext := filepath.Ext(out)
		if len(ext) > 20 {
			ext = ""
		}
		base := strings.TrimSuffix(out, ext)
		if len(base) > 80 {
			base = base[:80]
		}
		out = base + "-" + shortHash(s) + ext
	}
	return out
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:6])
}

// ---------------------------------------------------------------------------
// Event builder

type builtEvent struct {
	kind   string
	fields map[string]any
	time   string
}

type builder struct {
	outDir     string
	maxOutput  int
	rawFiles   int
	events     []builtEvent
	refNames   map[string]bool
	seenCalls  map[string]bool
	seenResult map[string]bool
	firstTime  string
	lastTime   string
	generated  int
	lastCallID string
	err        error
}

func newBuilder(outDir string, maxOutput, rawFiles int) *builder {
	if maxOutput <= 0 {
		maxOutput = defaultMaxOutput
	}
	return &builder{
		outDir: outDir, maxOutput: maxOutput, rawFiles: rawFiles,
		refNames: map[string]bool{}, seenCalls: map[string]bool{}, seenResult: map[string]bool{},
	}
}

func (b *builder) noteTime(t string) {
	if t == "" {
		return
	}
	if b.firstTime == "" {
		b.firstTime = t
	}
	b.lastTime = t
}

func (b *builder) addMessage(role, content, t string) {
	content = strings.TrimSpace(content)
	if content == "" {
		return
	}
	if role == "" {
		role = "user"
	}
	b.noteTime(t)
	fields := map[string]any{"role": role, "content": content}
	if t != "" {
		fields["time"] = t
	}
	b.events = append(b.events, builtEvent{kind: "message", fields: fields, time: t})
}

func (b *builder) nextCallID() string {
	for {
		b.generated++
		id := fmt.Sprintf("t%d", b.generated)
		if !b.seenCalls[id] {
			return id
		}
	}
}

func (b *builder) addToolCall(id, name string, args map[string]any, t string) {
	if id == "" {
		id = b.nextCallID()
	}
	if b.seenCalls[id] {
		return
	}
	b.seenCalls[id] = true
	b.lastCallID = id
	if name == "" {
		name = "tool"
	}
	if args == nil {
		args = map[string]any{}
	}
	b.noteTime(t)
	fields := map[string]any{"id": id, "name": name, "args": args}
	if t != "" {
		fields["time"] = t
	}
	b.events = append(b.events, builtEvent{kind: "tool_call", fields: fields, time: t})
}

func (b *builder) addToolResult(id string, ok bool, output, t string) {
	if id == "" {
		if b.lastCallID != "" {
			id = b.lastCallID
		} else {
			id = b.nextCallID()
		}
	}
	if b.seenResult[id] {
		return
	}
	b.seenResult[id] = true
	b.noteTime(t)
	output = scrubString(output)
	fields := map[string]any{"id": id, "ok": ok, "output": output}
	if len(output) > b.maxOutput {
		refName, err := b.writeToolRef(id, output)
		if err != nil {
			b.err = err
			return
		}
		fields["output"] = truncateUTF8(output, b.maxOutput)
		fields["truncated"] = true
		fields["ref"] = "raw/tool/" + refName + ".txt"
	}
	if t != "" {
		fields["time"] = t
	}
	b.events = append(b.events, builtEvent{kind: "tool_result", fields: fields, time: t})
}

func (b *builder) writeToolRef(id, output string) (string, error) {
	name := sanitizeToolID(id)
	for n := 2; b.refNames[name]; n++ {
		name = fmt.Sprintf("%s-%d", sanitizeToolID(id), n)
	}
	b.refNames[name] = true
	dir := filepath.Join(b.outDir, "raw", "tool")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("trace: create raw/tool: %w", err)
	}
	path := filepath.Join(dir, name+".txt")
	if err := os.WriteFile(path, []byte(output), 0o644); err != nil {
		return "", fmt.Errorf("trace: write tool output ref: %w", err)
	}
	b.rawFiles++
	return name, nil
}

func sanitizeToolID(id string) string {
	if id == "" {
		return "tool"
	}
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	for strings.Contains(out, "..") {
		out = strings.ReplaceAll(out, "..", "_")
	}
	out = strings.TrimLeft(out, ".")
	if out == "" || out == "." || out == ".." {
		out = "tool"
	}
	if len(out) > 80 {
		out = out[:64] + "-" + shortHash(id)
	}
	return out
}

func truncateUTF8(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8Start(s[cut]) {
		cut--
	}
	return s[:cut]
}

func utf8Start(b byte) bool {
	return b&0xC0 != 0x80
}

func (b *builder) addUsage(in, out int64, t string) {
	if in == 0 && out == 0 {
		return
	}
	b.noteTime(t)
	fields := map[string]any{"tokens_in": in, "tokens_out": out}
	if t != "" {
		fields["time"] = t
	}
	b.events = append(b.events, builtEvent{kind: "usage", fields: fields, time: t})
}

func (b *builder) addScore(value float64, t string) {
	b.noteTime(t)
	fields := map[string]any{"value": value}
	if t != "" {
		fields["time"] = t
	}
	b.events = append(b.events, builtEvent{kind: "score", fields: fields, time: t})
}

func (b *builder) finalized(header, tail map[string]any, now time.Time) []map[string]any {
	out := make([]map[string]any, 0, len(b.events)+2)

	start := cloneMap(header)
	if start == nil {
		start = map[string]any{}
	}
	start["schema_version"] = schemaVersion
	start["event"] = "run_start"
	start["step"] = 0
	if s, ok := start["time"].(string); !ok || strings.TrimSpace(s) == "" {
		t := b.firstTime
		if t == "" {
			t = now.Format(time.RFC3339)
		}
		start["time"] = t
	}
	scrubMap(start)
	out = append(out, start)

	for i, be := range b.events {
		ev := cloneMap(be.fields)
		if ev == nil {
			ev = map[string]any{}
		}
		ev["event"] = be.kind
		ev["step"] = i + 1
		scrubMap(ev)
		out = append(out, ev)
	}

	end := cloneMap(tail)
	if end == nil {
		end = map[string]any{}
	}
	end["event"] = "run_end"
	end["step"] = len(out)
	if s, ok := end["time"].(string); !ok || strings.TrimSpace(s) == "" {
		t := b.lastTime
		if t == "" {
			t = now.Format(time.RFC3339)
		}
		end["time"] = t
	}
	scrubMap(end)
	out = append(out, end)
	return out
}

// ---------------------------------------------------------------------------
// JSON and value helpers

func readJSONObjects(path string, fn func(map[string]any) bool) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	rd := bufio.NewReaderSize(f, 64*1024)
	for {
		line, readErr := rd.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if obj, ok := decodeObject(line); ok {
				if !fn(obj) {
					return
				}
			}
		}
		if readErr != nil {
			return
		}
	}
}

func decodeObject(line []byte) (map[string]any, bool) {
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, false
	}
	return obj, true
}

func decodeJSONString(text string) (any, bool) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	return v, true
}

func getString(obj map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := obj[k]; ok {
			if s, ok := v.(string); ok && s != "" {
				return s
			}
			if n, ok := asInt64(v); ok {
				return strconv.FormatInt(n, 10)
			}
		}
	}
	return ""
}

func getBool(obj map[string]any, keys ...string) (bool, bool) {
	for _, k := range keys {
		if v, ok := obj[k]; ok {
			switch x := v.(type) {
			case bool:
				return x, true
			case string:
				switch strings.ToLower(x) {
				case "true", "ok", "yes", "1":
					return true, true
				case "false", "no", "0", "error", "failed":
					return false, true
				}
			}
		}
	}
	return false, false
}

func getMap(obj map[string]any, key string) map[string]any {
	if v, ok := obj[key].(map[string]any); ok {
		return v
	}
	return nil
}

func getSlice(obj map[string]any, key string) []any {
	if v, ok := obj[key].([]any); ok {
		return v
	}
	return nil
}

func asString(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok
}

func asInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, err := x.Float64(); err == nil {
			return int64(f), true
		}
	case float64:
		return int64(x), true
	case float32:
		return int64(x), true
	case int:
		return int64(x), true
	case int64:
		return x, true
	case int32:
		return int64(x), true
	case uint:
		return int64(x), true
	case uint64:
		return int64(x), true
	}
	return 0, false
}

func asFloat64(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	}
	return 0, false
}

func parseArgs(v any) map[string]any {
	switch x := v.(type) {
	case map[string]any:
		if x == nil {
			return map[string]any{}
		}
		return x
	case string:
		if strings.TrimSpace(x) == "" {
			return map[string]any{}
		}
		if decoded, ok := decodeJSONString(x); ok {
			if m, ok := decoded.(map[string]any); ok {
				return m
			}
			return map[string]any{"input": decoded}
		}
		return map[string]any{"input": x}
	case nil:
		return map[string]any{}
	default:
		return map[string]any{"input": x}
	}
}

// extractText flattens message content (string, blocks, or maps) to text.
func extractText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var parts []string
		for _, item := range x {
			if t := extractText(item); strings.TrimSpace(t) != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		typ := strings.ToLower(getString(x, "type"))
		if typ == "image" || typ == "image_url" {
			return "[image]"
		}
		if typ == "encrypted_content" {
			return ""
		}
		for _, k := range []string{"text", "content", "output", "result", "message"} {
			if inner, ok := x[k]; ok {
				if s := extractText(inner); s != "" {
					return s
				}
			}
		}
		if typ == "tool-call" || typ == "tool_use" {
			return ""
		}
		return ""
	}
	return ""
}

// extractToolOutput flattens tool_result content; non-text structures fall
// back to compact JSON so information is not silently lost.
func extractToolOutput(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var parts []string
		for _, item := range x {
			if t := extractToolOutput(item); strings.TrimSpace(t) != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		if s, ok := x["text"].(string); ok {
			return s
		}
		for _, k := range []string{"content", "output", "result", "stdout", "stderr", "error", "message"} {
			if inner, ok := x[k]; ok {
				if s := extractToolOutput(inner); strings.TrimSpace(s) != "" {
					return s
				}
			}
		}
		raw, err := json.Marshal(x)
		if err == nil {
			return string(raw)
		}
	case nil:
		return ""
	default:
		raw, err := json.Marshal(x)
		if err == nil {
			return string(raw)
		}
		return fmt.Sprint(x)
	}
	return ""
}

func flattenOutput(v any) string {
	return extractToolOutput(v)
}

func timeString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return unixTimeString(n)
		}
	case float64:
		return unixTimeString(int64(x))
	case int64:
		return unixTimeString(x)
	case int:
		return unixTimeString(int64(x))
	}
	return ""
}

func unixTimeString(n int64) string {
	if n <= 0 {
		return ""
	}
	switch {
	case n >= 1_000_000_000_000_000: // nanoseconds
		return time.Unix(0, n).UTC().Format(time.RFC3339Nano)
	case n >= 1_000_000_000_000: // milliseconds (DSH)
		return time.Unix(0, n*1_000_000).UTC().Format(time.RFC3339Nano)
	default: // seconds
		return time.Unix(n, 0).UTC().Format(time.RFC3339Nano)
	}
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = cloneValue(v)
	}
	return out
}

func cloneValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneMap(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = cloneValue(item)
		}
		return out
	default:
		return x
	}
}

// ---------------------------------------------------------------------------
// Secret scrubbing

var (
	rePrivateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	reBearer     = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=\-]{8,}`)
	reProvider   = regexp.MustCompile(`\b(?:sk-(?:ant-|proj-)?[A-Za-z0-9_\-]{10,}|(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{10,}|github_pat_[A-Za-z0-9_]{20,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_\-]{20,}|xox[baprs]-[A-Za-z0-9\-]{10,})\b`)
	reAssign     = regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret|secret[_-]?key|authorization|password|passwd|token|secret)\s*[:=]\s*["']?[A-Za-z0-9._~+/=\-]{8,}["']?`)
)

func scrubString(s string) string {
	if s == "" {
		return s
	}
	if strings.Contains(s, "-----BEGIN") {
		s = rePrivateKey.ReplaceAllString(s, "[REDACTED PRIVATE KEY]")
	}
	s = reBearer.ReplaceAllString(s, "$1 [REDACTED]")
	s = reProvider.ReplaceAllString(s, "[REDACTED]")
	s = reAssign.ReplaceAllStringFunc(s, func(m string) string {
		idx := strings.IndexAny(m, ":=")
		if idx < 0 {
			return "[REDACTED]"
		}
		return strings.TrimRight(m[:idx], " \t") + "=[REDACTED]"
	})
	return s
}

func scrubMap(obj map[string]any) {
	for k, v := range obj {
		obj[k] = scrubField(k, v)
	}
}

// scrubField redacts values stored under obvious secret-bearing keys and
// applies pattern scrubbing to everything else.
func scrubField(key string, v any) any {
	if sensitiveKey(key) {
		if redacted, ok := redactSensitiveValue(v); ok {
			return redacted
		}
	}
	return scrubValue(v)
}

func sensitiveKey(key string) bool {
	norm := strings.ToLower(strings.TrimLeft(strings.TrimSpace(key), "."))
	norm = strings.NewReplacer("-", "_", " ", "_").Replace(norm)
	compact := strings.ReplaceAll(norm, "_", "")
	switch compact {
	case "authorization", "apikey", "xapikey", "accesstoken", "authtoken", "refreshtoken",
		"idtoken", "sessiontoken", "apitoken", "token", "secret", "clientsecret",
		"secretkey", "password", "passwd", "pwd", "cookie", "setcookie", "cookievalue",
		"credential", "credentials", "privatekey", "encryptionkey", "modelkey", "bearer":
		return true
	}
	for _, suffix := range []string{"_token", "_secret", "_password", "_passwd", "_api_key", "_credential", "_credentials", "_private_key"} {
		if strings.HasSuffix(norm, suffix) {
			return true
		}
	}
	return false
}

func redactSensitiveValue(v any) (any, bool) {
	switch x := v.(type) {
	case nil:
		return nil, true
	case string:
		if strings.TrimSpace(x) == "" {
			return x, true
		}
		return "[REDACTED]", true
	case json.Number, float64, float32, int, int64, int32, uint, uint64:
		return "[REDACTED]", true
	default:
		return nil, false
	}
}

func scrubValue(v any) any {
	switch x := v.(type) {
	case string:
		return scrubString(x)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, inner := range x {
			out[k] = scrubField(k, inner)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, inner := range x {
			out[i] = scrubValue(inner)
		}
		return out
	default:
		return v
	}
}
