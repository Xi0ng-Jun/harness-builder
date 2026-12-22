package productinstall

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"harness-builder/internal/products"
)

// Install installs built-in product opts.Product into opts.Dest without Docker.
// If opts.Dest already exists and is non-empty, it is reused only when it holds
// a valid matching product-install.json receipt and passing launcher checksum.
func Install(opts Options) (*Receipt, error) {
	spec, err := Lookup(opts.Product)
	if err != nil {
		return nil, err
	}
	desc, err := products.Lookup(spec.Name)
	if err != nil {
		return nil, err
	}
	dest, nonempty, err := validateDest(opts.Dest)
	if err != nil {
		return nil, err
	}
	if nonempty {
		existing, ok, err := checkExistingReceipt(dest, spec, desc)
		if ok {
			return existing, nil
		}
		return nil, err
	}

	rawEnv := opts.Env
	if rawEnv == nil {
		rawEnv = os.Environ()
	}
	envMap := envToMap(rawEnv)

	fromDir := strings.TrimSpace(opts.FromDir)
	if fromDir == "" {
		fromDir = strings.TrimSpace(envMap[SourceEnv])
	}

	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return nil, err
	}
	scratch, err := os.MkdirTemp(filepath.Dir(dest), ".hb-install-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(scratch)

	stage := filepath.Join(scratch, "product")
	if err := os.Mkdir(stage, 0o755); err != nil {
		return nil, err
	}

	var sourceDesc string
	if fromDir != "" {
		sourceDesc, err = installFromDir(spec, desc, fromDir, stage, scratch, opts, envMap, rawEnv)
	} else {
		sourceDesc, err = installFromNPM(spec, desc, spec.Package, true, stage, scratch, opts, envMap, rawEnv)
	}
	if err != nil {
		return nil, errors.New(Scrub(err.Error(), rawEnv))
	}

	if prob := products.RuntimeProblem(stage, desc); prob != "" {
		return nil, fmt.Errorf("installed %s is incomplete: %s", spec.Name, prob)
	}

	detected := ""
	if !opts.SkipVersionCheck {
		detected, err = products.ProbeVersion(desc, stage, 30*time.Second)
		if err != nil {
			return nil, fmt.Errorf("installed %s failed self-check: %s", spec.Name, Scrub(err.Error(), rawEnv))
		}
	}

	launcherStage := filepath.Join(stage, filepath.FromSlash(desc.Program))
	sum, err := fileSHA256(launcherStage)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	receipt := &Receipt{
		Product:         spec.Name,
		Package:         spec.Package,
		Version:         spec.Version,
		DetectedVersion: detected,
		Source:          sourceDesc,
		Dest:            dest,
		Executable:      filepath.Join(dest, filepath.FromSlash(desc.Program)),
		LauncherSHA256:  sum,
		InstalledAt:     now,
		UpdatedAt:       now,
		SiteTOML:        SiteTOML(spec.Name, dest),
	}
	if spec.Name == "dsh" {
		if info, err := os.Stat(filepath.Join(stage, "source")); err == nil && info.IsDir() {
			receipt.SourceDir = filepath.Join(dest, "source")
		}
	}
	if err := writeReceipt(stage, receipt); err != nil {
		return nil, err
	}
	if err := os.Chmod(stage, 0o755); err != nil {
		return nil, err
	}
	if err := os.Rename(stage, dest); err != nil {
		return nil, err
	}
	return receipt, nil
}

func findTarball(spec Spec, dir string) (string, error) {
	candidates := []string{}
	if spec.TGZ != "" {
		candidates = append(candidates, spec.TGZ)
	}
	candidates = append(candidates, spec.Name+".tgz")
	for _, name := range candidates {
		p := filepath.Join(dir, name)
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
			return p, nil
		}
	}
	matches, err := filepath.Glob(filepath.Join(dir, "*.tgz"))
	if err != nil {
		return "", err
	}
	var matching []string
	for _, m := range matches {
		base := filepath.Base(m)
		if strings.Contains(base, spec.Name) {
			matching = append(matching, m)
		}
	}
	if len(matching) == 1 {
		return matching[0], nil
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	return "", fmt.Errorf("no matching runtime tree or .tgz tarball for %s in %s", spec.Name, dir)
}

func installFromDir(spec Spec, desc products.Descriptor, fromDir, stage, scratch string, opts Options, envMap map[string]string, rawEnv []string) (string, error) {
	absFrom, err := expandPath(fromDir)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(absFrom)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("source directory %s not found", absFrom)
	}

	candidate := absFrom
	if sub := filepath.Join(absFrom, spec.Name); func() bool {
		fi, err := os.Stat(sub)
		return err == nil && fi.IsDir()
	}() {
		candidate = sub
	}

	// Pre-installed runtime tree.
	if products.RuntimeProblem(candidate, desc) == "" {
		if err := copyTree(candidate, stage); err != nil {
			return "", err
		}
		return "from-dir:" + candidate, nil
	}

	tgz, err := findTarball(spec, candidate)
	if err != nil && candidate != absFrom {
		tgz, err = findTarball(spec, absFrom)
	}
	if err != nil {
		return "", err
	}
	if err := verifyExpectedSHA256(tgz, opts.SHA256, filepath.Dir(tgz)); err != nil {
		return "", err
	}

	unpacked := filepath.Join(scratch, "unpacked")
	if err := extractTGZ(tgz, unpacked); err != nil {
		return "", err
	}

	tree := unpacked
	if products.RuntimeProblem(tree, desc) != "" {
		entries, _ := os.ReadDir(unpacked)
		if len(entries) == 1 && entries[0].IsDir() {
			sub := filepath.Join(unpacked, entries[0].Name())
			if products.RuntimeProblem(sub, desc) == "" {
				tree = sub
			}
		}
	}
	if products.RuntimeProblem(tree, desc) == "" {
		if err := copyTree(tree, stage); err != nil {
			return "", err
		}
		return "from-tgz:" + tgz, nil
	}

	// Otherwise treat the tarball as an npm package tarball and install via host npm.
	if _, err := installFromNPM(spec, desc, tgz, false, stage, scratch, opts, envMap, rawEnv); err != nil {
		return "", err
	}
	return "from-tgz:" + tgz, nil
}

func resolveTool(name string, envMap map[string]string) (string, error) {
	if filepath.IsAbs(name) {
		if info, err := os.Stat(name); err == nil && !info.IsDir() {
			return name, nil
		}
		return "", fmt.Errorf("%s not found", name)
	}
	search := safePATH(envMap)
	for _, dir := range strings.Split(search, string(os.PathListSeparator)) {
		p := filepath.Join(dir, name)
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s not found on PATH; install Node.js/npm or pass --from-dir", name)
}

func installFromNPM(spec Spec, desc products.Descriptor, pkgArg string, online bool, stage, scratch string, opts Options, envMap map[string]string, rawEnv []string) (string, error) {
	npmName := opts.NPM
	if npmName == "" {
		npmName = "npm"
	}
	nodeName := opts.Node
	if nodeName == "" {
		nodeName = "node"
	}
	npmBin, err := resolveTool(npmName, envMap)
	if err != nil {
		return "", err
	}
	nodeBin, err := resolveTool(nodeName, envMap)
	if err != nil {
		return "", err
	}

	npmHome := filepath.Join(scratch, "npm-home")
	npmCache := filepath.Join(scratch, "npm-cache")
	prefix := filepath.Join(scratch, "npm-prefix")
	for _, d := range []string{npmHome, npmCache, prefix} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", err
		}
	}
	cmdEnv := scrubbedNPMClientEnv(envMap, npmHome, npmCache)

	// For pinned DSH from registry, pack and verify SHA-512 SRI first.
	installTarget := pkgArg
	if online && spec.Name == "dsh" && spec.SRI != "" && spec.TGZ != "" {
		packDir := filepath.Join(scratch, "pack")
		if err := os.MkdirAll(packDir, 0o755); err != nil {
			return "", err
		}
		packArgs := []string{npmBin, "pack", "--pack-destination=" + packDir, spec.Package}
		if out, err := runCmd(packArgs, cmdEnv, opts.Stream, rawEnv); err != nil {
			return "", fmt.Errorf("packing %s failed: %s", spec.Package, out)
		}
		tgz := filepath.Join(packDir, spec.TGZ)
		got, err := fileSHA512Base64(tgz)
		if err != nil {
			return "", fmt.Errorf("reading packed %s failed: %w", spec.TGZ, err)
		}
		if got != spec.SRI {
			return "", fmt.Errorf("SRI mismatch for %s", spec.TGZ)
		}
		installTarget = tgz
	}

	args := []string{npmBin, "install", "--global", "--no-audit", "--no-fund", "--prefix", prefix}
	if !online {
		args = append(args, "--offline")
	}
	args = append(args, installTarget)
	if out, err := runCmd(args, cmdEnv, opts.Stream, rawEnv); err != nil {
		detail := ""
		if out != "" {
			detail = "\n" + out
		}
		return "", fmt.Errorf("installing %s (%s) failed: %v%s", spec.Name, spec.Package, err, detail)
	}

	if err := finalizeLayout(spec, desc, prefix, stage, nodeBin); err != nil {
		return "", err
	}
	return "npm:" + spec.Package, nil
}

func runCmd(argv, env []string, stream io.Writer, scrubEnv []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = env
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return "", err
	}
	var tail []string
	var buf bytes.Buffer
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		clean := Scrub(scanner.Text(), scrubEnv)
		if stream != nil {
			_, _ = io.WriteString(stream, clean+"\n")
		}
		tail = append(tail, clean)
		if len(tail) > 40 {
			tail = tail[1:]
		}
	}
	err = cmd.Wait()
	buf.WriteString(strings.Join(tail, "\n"))
	return strings.TrimSpace(buf.String()), err
}

func finalizeLayout(spec Spec, desc products.Descriptor, prefix, stage, nodeBin string) error {
	// If the npm command (or stub) produced a complete runtime directly in prefix, use it.
	switch spec.Name {
	case "claude-code":
		return finalizeClaudeCode(prefix, stage, nodeBin)
	case "codex":
		return finalizeCodex(prefix, stage)
	case "dsh":
		return finalizeDSH(prefix, stage, nodeBin)
	default:
		if products.RuntimeProblem(prefix, desc) == "" {
			return copyTree(prefix, stage)
		}
		return fmt.Errorf("unsupported product layout %s", spec.Name)
	}
}

func isELF(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	n, _ := f.Read(magic[:])
	return n == 4 && magic[0] == 0x7f && magic[1] == 'E' && magic[2] == 'L' && magic[3] == 'F'
}

func findNodeModule(prefix, pkg string) string {
	for _, rel := range []string{
		filepath.Join("lib", "node_modules", pkg),
		filepath.Join("node_modules", pkg),
	} {
		p := filepath.Join(prefix, rel)
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			return p
		}
	}
	return ""
}

func writeWrapper(dst, body string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, []byte(body), 0o755)
}

func finalizeClaudeCode(prefix, stage, nodeBin string) error {
	if err := copyTree(prefix, stage); err != nil {
		return err
	}
	entry := filepath.Join(stage, "bin", "claude")
	linfo, err := os.Lstat(entry)
	if err != nil {
		return errors.New("claude launcher missing after npm install")
	}
	if linfo.Mode()&os.ModeSymlink == 0 && linfo.Mode().IsRegular() {
		return os.Chmod(entry, 0o755)
	}
	real, err := filepath.EvalSymlinks(entry)
	if err != nil {
		return err
	}
	realStage, err := filepath.EvalSymlinks(stage)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(realStage, real)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return errors.New("claude symlink target escapes runtime directory")
	}
	if err := os.Remove(entry); err != nil {
		return err
	}
	execPrefix := ""
	if isELF(real) {
		if err := os.Chmod(real, 0o755); err != nil {
			return err
		}
	} else {
		if err := os.MkdirAll(filepath.Join(stage, "bin"), 0o755); err != nil {
			return err
		}
		if err := copyFile(nodeBin, filepath.Join(stage, "bin", "node"), 0o755); err != nil {
			return err
		}
		execPrefix = `"$D/bin/node" `
	}
	body := fmt.Sprintf("#!/bin/sh\nset -eu\nS=$(readlink -f -- \"$0\" 2>/dev/null || printf '%%s' \"$0\")\nD=$(CDPATH= cd -- \"$(dirname -- \"$S\")/..\" && pwd)\nPATH=\"$D/bin:$PATH\"\nexport PATH\nexec %s\"$D/%s\" \"$@\"\n", execPrefix, filepath.ToSlash(rel))
	return writeWrapper(entry, body)
}

func finalizeCodex(prefix, stage string) error {
	scope := findNodeModule(prefix, "@openai")
	pkg := findNodeModule(prefix, filepath.Join("@openai", "codex"))
	if scope == "" || pkg == "" {
		// Support simple stub layout that puts bin/codex directly in prefix.
		if info, err := os.Stat(filepath.Join(prefix, "bin", "codex")); err == nil && info.Mode().IsRegular() {
			return copyTree(prefix, stage)
		}
		return errors.New("codex package not found after npm install")
	}
	triple := ""
	switch runtime.GOARCH {
	case "amd64":
		triple = "x86_64-unknown-linux-musl"
	case "arm64":
		triple = "aarch64-unknown-linux-musl"
	default:
		return fmt.Errorf("unsupported architecture: %s", runtime.GOARCH)
	}
	var bins, rgs []string
	_ = filepath.WalkDir(scope, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		slash := filepath.ToSlash(p)
		if strings.HasSuffix(slash, "/vendor/"+triple+"/bin/codex") || strings.HasSuffix(slash, "/vendor/"+triple+"/codex/codex") {
			bins = append(bins, p)
		}
		if strings.HasSuffix(slash, "/vendor/"+triple+"/codex-path/rg") || strings.HasSuffix(slash, "/vendor/"+triple+"/path/rg") {
			rgs = append(rgs, p)
		}
		return nil
	})
	if len(bins) != 1 {
		return fmt.Errorf("expected 1 codex binary for %s, found %d", triple, len(bins))
	}
	if err := os.MkdirAll(filepath.Join(stage, "bin"), 0o755); err != nil {
		return err
	}
	if err := copyFile(bins[0], filepath.Join(stage, "bin", "codex"), 0o755); err != nil {
		return err
	}
	if len(rgs) > 0 {
		_ = copyFile(rgs[0], filepath.Join(stage, "bin", "rg"), 0o755)
	}
	if pkgJSON := filepath.Join(pkg, "package.json"); func() bool { _, e := os.Stat(pkgJSON); return e == nil }() {
		if err := copyFile(pkgJSON, filepath.Join(stage, "package.json"), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func finalizeDSH(prefix, stage, nodeBin string) error {
	cli := findNodeModule(prefix, filepath.Join("@deepseek-ai", "dsh"))
	if cli == "" {
		if info, err := os.Stat(filepath.Join(prefix, "bin", "dsh")); err == nil && info.Mode().IsRegular() {
			return copyTree(prefix, stage)
		}
		return errors.New("dsh package not found after npm install")
	}
	if err := copyTree(cli, filepath.Join(stage, "runtime")); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(stage, "bin"), 0o755); err != nil {
		return err
	}
	if err := copyFile(nodeBin, filepath.Join(stage, "bin", "node"), 0o755); err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(stage, "runtime", "package.json"))
	if err != nil {
		return err
	}
	var pkg struct {
		Bin json.RawMessage `json:"bin"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return err
	}
	var binRel string
	if err := json.Unmarshal(pkg.Bin, &binRel); err != nil {
		var m map[string]string
		if err2 := json.Unmarshal(pkg.Bin, &m); err2 == nil {
			binRel = m["dsh"]
		}
	}
	binRel = path.Clean(strings.TrimPrefix(binRel, "./"))
	if binRel == "" || binRel == "." || strings.HasPrefix(binRel, "..") || path.IsAbs(binRel) {
		return errors.New("invalid dsh package bin entry")
	}
	body := fmt.Sprintf("#!/bin/sh\nset -eu\nS=$(readlink -f -- \"$0\" 2>/dev/null || printf '%%s' \"$0\")\nD=$(CDPATH= cd -- \"$(dirname -- \"$S\")/..\" && pwd)\nPATH=\"$D/bin:$PATH\"\nexport PATH\nexec \"$D/bin/node\" \"$D/runtime/%s\" \"$@\"\n", binRel)
	return writeWrapper(filepath.Join(stage, "bin", "dsh"), body)
}
