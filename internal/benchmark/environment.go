package benchmark

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"harness-builder/internal/identity"
)

// Typed environment and image-locking error codes.
const (
	ErrCodeImageUnlocked           = "IMAGE_UNLOCKED"
	ErrCodeEnvironmentIncompatible = "ENVIRONMENT_INCOMPATIBLE"
	ErrCodeEnvironmentInvalid      = "ENVIRONMENT_INVALID"
)

// EnvironmentError carries a stable machine-readable code (IMAGE_UNLOCKED,
// ENVIRONMENT_INCOMPATIBLE, ENVIRONMENT_INVALID) for plan, CLI, and runtime gates.
type EnvironmentError struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

func (e *EnvironmentError) Error() string {
	return e.Code + ": " + e.Detail
}

func envErr(code, format string, args ...any) error {
	return &EnvironmentError{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// IsEnvironmentError reports whether err has EnvironmentError.Code == code.
func IsEnvironmentError(err error, code string) bool {
	var ee *EnvironmentError
	if errors.As(err, &ee) && ee.Code == code {
		return true
	}
	return err != nil && strings.HasPrefix(err.Error(), code+":")
}

var (
	lockedImageIDPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	platformPattern      = regexp.MustCompile(`^[a-z0-9]+(/[a-z0-9._-]+)+$`)
	uidDigitsPattern     = regexp.MustCompile(`^[0-9]+$`)
	posixUserPattern     = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.-]{0,63}$`)
)

// IsLockedImageID reports whether s is a canonical local Docker image digest
// ("sha256:<64 lowercase hex>").
func IsLockedImageID(s string) bool {
	return lockedImageIDPattern.MatchString(s)
}

// ValidateLockedImageID rejects empty or mutable image tags without a locked
// sha256:<64 lowercase hex> image_id.
func ValidateLockedImageID(imageID, imageRef, label string) error {
	if IsLockedImageID(imageID) {
		return nil
	}
	shown := imageID
	if shown == "" {
		shown = imageRef
	}
	if shown == "" {
		return envErr(ErrCodeImageUnlocked, "%s requires a locked container image_id (sha256:<64 lowercase hex>); run hb-host bench lock-images", label)
	}
	return envErr(ErrCodeImageUnlocked, "%s image %q is unlocked or not a canonical local image_id (sha256:<64 lowercase hex>); run hb-host bench lock-images", label, shown)
}

// ValidatePlatform checks an OCI os/arch[/variant] platform string.
func ValidatePlatform(platform string) error {
	if platform == "" {
		return nil
	}
	if !platformPattern.MatchString(platform) {
		return envErr(ErrCodeEnvironmentInvalid, "platform %q must match os/arch (e.g. linux/amd64)", platform)
	}
	return nil
}

// ValidateContainerWorkDir requires an explicit, clean, absolute, non-root
// container working directory with no ".." or control characters.
func ValidateContainerWorkDir(workdir string) error {
	if workdir == "" {
		return envErr(ErrCodeEnvironmentInvalid, "container workdir is required and must be a clean non-root absolute path")
	}
	for _, part := range strings.Split(workdir, "/") {
		if part == ".." || part == "." {
			return envErr(ErrCodeEnvironmentInvalid, "container workdir %q must be clean without '.' or '..'", workdir)
		}
	}
	if !filepath.IsAbs(workdir) || filepath.Clean(workdir) != workdir || workdir == "/" || strings.ContainsAny(workdir, ",\"\n\r\x00") {
		return envErr(ErrCodeEnvironmentInvalid, "container workdir %q must be a clean non-root absolute path", workdir)
	}
	return nil
}

func checkUserToken(tok string) (isRoot, ok bool) {
	if tok == "" {
		return false, false
	}
	if uidDigitsPattern.MatchString(tok) {
		return strings.TrimLeft(tok, "0") == "", true
	}
	if posixUserPattern.MatchString(tok) {
		return strings.EqualFold(tok, "root"), true
	}
	return false, false
}

// ValidateContainerUser requires an explicit non-root container user (named
// user[:group] like "agent" or numeric uid[:gid] like "1000:1000") and refuses
// "", "0", "0:*", "*:0", "root", "root:*", and "*:root".
func ValidateContainerUser(user string) error {
	if user == "" || strings.Count(user, ":") > 1 {
		return envErr(ErrCodeEnvironmentInvalid, "container user %q must be an explicit non-root user or uid[:gid]", user)
	}
	u, g, hasGroup := strings.Cut(user, ":")
	uRoot, uOK := checkUserToken(u)
	if !uOK {
		return envErr(ErrCodeEnvironmentInvalid, "container user %q is not a valid user name or numeric UID", user)
	}
	if uRoot {
		return envErr(ErrCodeEnvironmentInvalid, "container user %q maps to root and is refused", user)
	}
	if hasGroup {
		gRoot, gOK := checkUserToken(g)
		if !gOK {
			return envErr(ErrCodeEnvironmentInvalid, "container user %q has invalid group", user)
		}
		if gRoot {
			return envErr(ErrCodeEnvironmentInvalid, "container user %q maps to root group and is refused", user)
		}
	}
	return nil
}

// ValidateEnvironmentVars checks static environment variable declarations.
func ValidateEnvironmentVars(env map[string]string) error {
	for k, v := range env {
		if !envNamePattern.MatchString(k) {
			return envErr(ErrCodeEnvironmentInvalid, "invalid environment variable name %q", k)
		}
		if strings.ContainsAny(v, "\n\r\x00") || v == "<redacted>" {
			return envErr(ErrCodeEnvironmentInvalid, "invalid value for environment variable %q", k)
		}
	}
	return nil
}

// EnvironmentMount declares a container mount specification on an environment.
type EnvironmentMount struct {
	Source   string `json:"source,omitempty" toml:"source"`
	Target   string `json:"target" toml:"target"`
	ReadOnly bool   `json:"read_only,omitempty" toml:"read_only"`
}

// ValidateEnvironmentMounts checks declared mount targets for safety.
func ValidateEnvironmentMounts(mounts []EnvironmentMount) error {
	seen := map[string]bool{}
	for _, m := range mounts {
		if m.Target == "" || !filepath.IsAbs(m.Target) || filepath.Clean(m.Target) != m.Target || m.Target == "/" || strings.ContainsAny(m.Target, ",\"\n\r\x00") {
			return envErr(ErrCodeEnvironmentInvalid, "invalid mount target %q", m.Target)
		}
		for _, bad := range []string{"/proc", "/sys", "/dev"} {
			if m.Target == bad || strings.HasPrefix(m.Target, bad+"/") {
				return envErr(ErrCodeEnvironmentInvalid, "forbidden mount target %q", m.Target)
			}
		}
		if seen[m.Target] {
			return envErr(ErrCodeEnvironmentInvalid, "duplicate mount target %q", m.Target)
		}
		seen[m.Target] = true
		if m.Source != "" && (strings.ContainsAny(m.Source, ",\"\n\r\x00") || slices.Contains(strings.Split(filepath.ToSlash(m.Source), "/"), "..")) {
			return envErr(ErrCodeEnvironmentInvalid, "invalid mount source %q", m.Source)
		}
	}
	return nil
}

// EnvironmentProfile declares a benchmark task, product, or matrix environment.
type EnvironmentProfile struct {
	ID             string             `json:"id,omitempty" toml:"id"`
	Backend        string             `json:"backend,omitempty" toml:"backend"`
	Image          string             `json:"image,omitempty" toml:"image"`
	DockerImage    string             `json:"docker_image,omitempty" toml:"docker_image"`
	ImageRef       string             `json:"image_ref,omitempty" toml:"image_ref"`
	ImageID        string             `json:"image_id,omitempty" toml:"image_id"`
	Platform       string             `json:"platform,omitempty" toml:"platform"`
	WorkDir        string             `json:"workdir,omitempty" toml:"workdir"`
	User           string             `json:"user,omitempty" toml:"user"`
	Entrypoint     []string           `json:"entrypoint,omitempty" toml:"entrypoint"`
	Env            map[string]string  `json:"env,omitempty" toml:"env"`
	Mounts         []EnvironmentMount `json:"mounts,omitempty" toml:"mounts"`
	ReadOnlyRootFS *bool              `json:"read_only_rootfs,omitempty" toml:"read_only_rootfs"`
	Network        string             `json:"network,omitempty" toml:"network"`
	FixedImage     bool               `json:"fixed_image,omitempty" toml:"fixed_image"`
}

// MatrixBinding is [benchmark.matrix.<env>.<product>], with optional per-role
// overrides ([benchmark.matrix.<env>.<product>.<role>]).
type MatrixBinding struct {
	EnvironmentProfile
	Solver    *EnvironmentProfile `json:"solver,omitempty" toml:"solver"`
	Developer *EnvironmentProfile `json:"developer,omitempty" toml:"developer"`
	Verifier  *EnvironmentProfile `json:"verifier,omitempty" toml:"verifier"`
}

// IsEmpty reports whether p carries no environment configuration fields.
func (p EnvironmentProfile) IsEmpty() bool {
	return p.Backend == "" && p.Image == "" && p.DockerImage == "" && p.ImageRef == "" && p.ImageID == "" &&
		p.Platform == "" && p.WorkDir == "" && p.User == "" && len(p.Entrypoint) == 0 &&
		len(p.Env) == 0 && len(p.Mounts) == 0 && p.ReadOnlyRootFS == nil && p.Network == "" && !p.FixedImage
}

// IsContainer reports whether p specifies container image or docker backend fields.
func (p EnvironmentProfile) IsContainer() bool {
	return p.Backend == BackendDocker || p.Image != "" || p.DockerImage != "" || p.ImageRef != "" || p.ImageID != ""
}

// Normalized canonicalizes Image/DockerImage aliases into ImageRef/ImageID and
// validates structural fields without yet requiring defaults to be filled.
func (p EnvironmentProfile) Normalized(label string) (EnvironmentProfile, error) {
	out := p
	out.Entrypoint = slices.Clone(p.Entrypoint)
	if len(p.Env) > 0 {
		out.Env = maps.Clone(p.Env)
	}
	if len(p.Mounts) > 0 {
		out.Mounts = slices.Clone(p.Mounts)
	}
	if out.ImageID != "" && !IsLockedImageID(out.ImageID) {
		return out, ValidateLockedImageID(out.ImageID, out.ImageRef, label)
	}
	for _, rawImg := range []string{out.DockerImage, out.Image} {
		if rawImg == "" {
			continue
		}
		if IsLockedImageID(rawImg) {
			if out.ImageID != "" && out.ImageID != rawImg {
				return out, envErr(ErrCodeEnvironmentIncompatible, "%s declares conflicting image_id values (%s vs %s)", label, out.ImageID, rawImg)
			}
			out.ImageID = rawImg
		} else {
			if out.ImageRef != "" && out.ImageRef != rawImg {
				return out, envErr(ErrCodeEnvironmentIncompatible, "%s declares conflicting image_ref values (%s vs %s)", label, out.ImageRef, rawImg)
			}
			out.ImageRef = rawImg
		}
	}
	out.Image, out.DockerImage = "", ""
	if out.ImageID != "" || out.ImageRef != "" {
		if out.Backend != "" && out.Backend != BackendDocker {
			return out, envErr(ErrCodeEnvironmentIncompatible, "%s sets container image with non-docker backend %q", label, out.Backend)
		}
		if out.Backend == "" {
			out.Backend = BackendDocker
		}
	}
	if err := ValidatePlatform(out.Platform); err != nil {
		return out, err
	}
	if out.WorkDir != "" {
		if err := ValidateContainerWorkDir(out.WorkDir); err != nil {
			return out, err
		}
	}
	if out.User != "" {
		if err := ValidateContainerUser(out.User); err != nil {
			return out, err
		}
	}
	if len(out.Entrypoint) > 0 && strings.TrimSpace(out.Entrypoint[0]) == "" {
		return out, envErr(ErrCodeEnvironmentInvalid, "%s entrypoint[0] must not be empty", label)
	}
	if err := ValidateEnvironmentVars(out.Env); err != nil {
		return out, err
	}
	if err := ValidateEnvironmentMounts(out.Mounts); err != nil {
		return out, err
	}
	if out.Backend == BackendDocker {
		if out.Network != "" && out.Network != "none" {
			return out, envErr(ErrCodeEnvironmentInvalid, "%s network %q must be none for docker", label, out.Network)
		}
		if out.ReadOnlyRootFS != nil && !*out.ReadOnlyRootFS {
			return out, envErr(ErrCodeEnvironmentInvalid, "%s read_only_rootfs=false is refused for docker", label)
		}
	}
	return out, nil
}

// ExecutionProfile is the immutable resolved execution contract for a
// (task_environment, product, role) triple.
type ExecutionProfile struct {
	TaskEnvironment string             `json:"task_environment,omitempty"`
	Product         string             `json:"product,omitempty"`
	Role            string             `json:"role"`
	Backend         string             `json:"backend"`
	ImageRef        string             `json:"image_ref,omitempty"`
	ImageID         string             `json:"image_id,omitempty"`
	Platform        string             `json:"platform,omitempty"`
	WorkDir         string             `json:"workdir,omitempty"`
	User            string             `json:"user,omitempty"`
	Entrypoint      []string           `json:"entrypoint,omitempty"`
	Env             map[string]string  `json:"env,omitempty"`
	Mounts          []EnvironmentMount `json:"mounts,omitempty"`
	ReadOnlyRootFS  bool               `json:"read_only_rootfs,omitempty"`
	Network         string             `json:"network,omitempty"`
	CPUs            float64            `json:"cpus,omitempty"`
	MemoryMiB       int64              `json:"memory_mib,omitempty"`
	PIDs            int64              `json:"pids,omitempty"`
}

// Digest returns the canonical SHA-256 identity digest of ep.
func (ep ExecutionProfile) Digest() (string, error) {
	return digestOf(ep)
}

// EnvList returns sorted KEY=VALUE entries for ep.Env.
func (ep ExecutionProfile) EnvList() []string {
	if len(ep.Env) == 0 {
		return nil
	}
	out := make([]string, 0, len(ep.Env))
	for _, k := range slices.Sorted(maps.Keys(ep.Env)) {
		out = append(out, k+"="+ep.Env[k])
	}
	return out
}

// ParseCatalogEnvironment extracts structured EnvironmentProfile fields from a
// catalog.json environments.<id> JSON object while tolerating custom metadata keys.
func ParseCatalogEnvironment(id string, raw json.RawMessage) (EnvironmentProfile, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return EnvironmentProfile{ID: id}, nil
	}
	v, err := identity.Decode(raw)
	if err != nil {
		return EnvironmentProfile{}, fmt.Errorf("CATALOG_INVALID: environment %s: %w", id, err)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return EnvironmentProfile{}, fmt.Errorf("CATALOG_INVALID: environment %s must be an object", id)
	}
	known := map[string]any{}
	for _, k := range []string{
		"backend", "image", "docker_image", "image_ref", "image_id",
		"platform", "workdir", "user", "entrypoint", "env",
		"mounts", "read_only_rootfs", "network", "fixed_image",
	} {
		if val, has := obj[k]; has {
			known[k] = val
		}
	}
	var ep EnvironmentProfile
	if len(known) > 0 {
		buf, err := json.Marshal(known)
		if err != nil {
			return EnvironmentProfile{}, err
		}
		if err := json.Unmarshal(buf, &ep); err != nil {
			return EnvironmentProfile{}, envErr(ErrCodeEnvironmentInvalid, "environment %s: %v", id, err)
		}
	}
	ep.ID = id
	return ep, nil
}

// MergeTaskEnvironment reconciles a catalog task environment declaration with
// an optional [benchmark.environments.<id>] declaration from project.toml.
func MergeTaskEnvironment(catEnv, projEnv EnvironmentProfile) (EnvironmentProfile, error) {
	id := catEnv.ID
	if id == "" {
		id = projEnv.ID
	}
	label := "environment " + id
	cNorm, err := catEnv.Normalized(label + " (catalog)")
	if err != nil {
		return EnvironmentProfile{}, err
	}
	if projEnv.IsEmpty() {
		cNorm.ID = id
		if cNorm.IsContainer() {
			if err := ValidateLockedImageID(cNorm.ImageID, cNorm.ImageRef, label); err != nil {
				return EnvironmentProfile{}, err
			}
		}
		return cNorm, nil
	}
	pNorm, err := projEnv.Normalized(label + " (project)")
	if err != nil {
		return EnvironmentProfile{}, err
	}
	if pNorm.IsContainer() {
		if err := ValidateLockedImageID(pNorm.ImageID, pNorm.ImageRef, label); err != nil {
			return EnvironmentProfile{}, err
		}
		if err := ValidateContainerWorkDir(pNorm.WorkDir); err != nil {
			return EnvironmentProfile{}, err
		}
		if err := ValidateContainerUser(pNorm.User); err != nil {
			return EnvironmentProfile{}, err
		}
	}
	if cNorm.Backend != "" && pNorm.Backend != "" && cNorm.Backend != pNorm.Backend {
		return EnvironmentProfile{}, envErr(ErrCodeEnvironmentIncompatible, "%s backend %q conflicts with catalog backend %q", label, pNorm.Backend, cNorm.Backend)
	}
	if cNorm.ImageID != "" && pNorm.ImageID != "" && cNorm.ImageID != pNorm.ImageID {
		return EnvironmentProfile{}, envErr(ErrCodeEnvironmentIncompatible, "%s image_id %s conflicts with catalog image_id %s", label, pNorm.ImageID, cNorm.ImageID)
	}
	if cNorm.Platform != "" && pNorm.Platform != "" && cNorm.Platform != pNorm.Platform {
		return EnvironmentProfile{}, envErr(ErrCodeEnvironmentIncompatible, "%s platform %q conflicts with catalog platform %q", label, pNorm.Platform, cNorm.Platform)
	}
	if cNorm.WorkDir != "" && pNorm.WorkDir != "" && cNorm.WorkDir != pNorm.WorkDir {
		return EnvironmentProfile{}, envErr(ErrCodeEnvironmentIncompatible, "%s workdir %q conflicts with catalog workdir %q", label, pNorm.WorkDir, cNorm.WorkDir)
	}
	if cNorm.User != "" && pNorm.User != "" && cNorm.User != pNorm.User {
		return EnvironmentProfile{}, envErr(ErrCodeEnvironmentIncompatible, "%s user %q conflicts with catalog user %q", label, pNorm.User, cNorm.User)
	}
	if len(cNorm.Entrypoint) > 0 && len(pNorm.Entrypoint) > 0 && !slices.Equal(cNorm.Entrypoint, pNorm.Entrypoint) {
		return EnvironmentProfile{}, envErr(ErrCodeEnvironmentIncompatible, "%s entrypoint %v conflicts with catalog entrypoint %v", label, pNorm.Entrypoint, cNorm.Entrypoint)
	}
	mergedEnv, err := mergeEnvStrict(cNorm.Env, pNorm.Env, nil, label)
	if err != nil {
		return EnvironmentProfile{}, err
	}
	mergedMounts, err := mergeMountsStrict(cNorm.Mounts, pNorm.Mounts, nil, label)
	if err != nil {
		return EnvironmentProfile{}, err
	}
	out := EnvironmentProfile{
		ID:             id,
		Backend:        firstNonEmpty(pNorm.Backend, cNorm.Backend),
		ImageRef:       firstNonEmpty(pNorm.ImageRef, cNorm.ImageRef),
		ImageID:        firstNonEmpty(pNorm.ImageID, cNorm.ImageID),
		Platform:       firstNonEmpty(pNorm.Platform, cNorm.Platform),
		WorkDir:        firstNonEmpty(pNorm.WorkDir, cNorm.WorkDir),
		User:           firstNonEmpty(pNorm.User, cNorm.User),
		Entrypoint:     firstSlice(pNorm.Entrypoint, cNorm.Entrypoint),
		Env:            mergedEnv,
		Mounts:         mergedMounts,
		ReadOnlyRootFS: firstBoolPtr(pNorm.ReadOnlyRootFS, cNorm.ReadOnlyRootFS),
		Network:        firstNonEmpty(pNorm.Network, cNorm.Network),
		FixedImage:     cNorm.FixedImage || pNorm.FixedImage || cNorm.ImageID != "" || pNorm.ImageID != "",
	}
	if out.IsContainer() {
		if err := ValidateLockedImageID(out.ImageID, out.ImageRef, label); err != nil {
			return EnvironmentProfile{}, err
		}
	}
	return out, nil
}

// ForRole resolves the matrix override for role ("solver", "developer", "verifier").
func (m MatrixBinding) ForRole(role string) (EnvironmentProfile, bool, error) {
	var sub *EnvironmentProfile
	switch role {
	case "solver":
		sub = m.Solver
	case "developer":
		sub = m.Developer
	case "verifier":
		sub = m.Verifier
	default:
		return EnvironmentProfile{}, false, envErr(ErrCodeEnvironmentInvalid, "unknown role %q", role)
	}
	baseEmpty := m.EnvironmentProfile.IsEmpty()
	if baseEmpty && (sub == nil || sub.IsEmpty()) {
		return EnvironmentProfile{}, false, nil
	}
	if sub == nil || sub.IsEmpty() {
		// Base [benchmark.matrix.<env>.<product>] applies to solver (or when key itself is role name).
		return m.EnvironmentProfile, true, nil
	}
	if baseEmpty {
		return *sub, true, nil
	}
	merged, err := MergeEnvironmentOverlay(m.EnvironmentProfile, *sub, "matrix."+role)
	return merged, true, err
}

// MergeEnvironmentOverlay overlays child onto parent (for role -> product or
// matrix base -> matrix role overrides), rejecting conflicting platforms.
func MergeEnvironmentOverlay(parent, child EnvironmentProfile, label string) (EnvironmentProfile, error) {
	pNorm, err := parent.Normalized(label + " base")
	if err != nil {
		return EnvironmentProfile{}, err
	}
	cNorm, err := child.Normalized(label)
	if err != nil {
		return EnvironmentProfile{}, err
	}
	if pNorm.Platform != "" && cNorm.Platform != "" && pNorm.Platform != cNorm.Platform {
		return EnvironmentProfile{}, envErr(ErrCodeEnvironmentIncompatible, "%s platform %q conflicts with base platform %q", label, cNorm.Platform, pNorm.Platform)
	}
	out := pNorm
	if cNorm.ID != "" {
		out.ID = cNorm.ID
	}
	if cNorm.Backend != "" {
		out.Backend = cNorm.Backend
	}
	if cNorm.ImageID != "" || cNorm.ImageRef != "" {
		out.ImageID = cNorm.ImageID
		out.ImageRef = cNorm.ImageRef
	}
	if cNorm.Platform != "" {
		out.Platform = cNorm.Platform
	}
	if cNorm.WorkDir != "" {
		out.WorkDir = cNorm.WorkDir
	}
	if cNorm.User != "" {
		out.User = cNorm.User
	}
	if len(cNorm.Entrypoint) > 0 {
		out.Entrypoint = slices.Clone(cNorm.Entrypoint)
	}
	if len(cNorm.Env) > 0 {
		if out.Env == nil {
			out.Env = map[string]string{}
		}
		for k, v := range cNorm.Env {
			out.Env[k] = v
		}
	}
	if len(cNorm.Mounts) > 0 {
		byTarget := map[string]EnvironmentMount{}
		var order []string
		for _, m := range out.Mounts {
			byTarget[m.Target] = m
			order = append(order, m.Target)
		}
		for _, m := range cNorm.Mounts {
			if _, seen := byTarget[m.Target]; !seen {
				order = append(order, m.Target)
			}
			byTarget[m.Target] = m
		}
		out.Mounts = make([]EnvironmentMount, 0, len(order))
		for _, t := range order {
			out.Mounts = append(out.Mounts, byTarget[t])
		}
	}
	if cNorm.ReadOnlyRootFS != nil {
		out.ReadOnlyRootFS = cNorm.ReadOnlyRootFS
	}
	if cNorm.Network != "" {
		out.Network = cNorm.Network
	}
	out.FixedImage = pNorm.FixedImage || cNorm.FixedImage
	return out, nil
}

// ResolveExecutionProfile resolves and validates compatibility across a task
// environment, a product/role environment, and optional explicit matrix bindings.
func ResolveExecutionProfile(taskEnv, productEnv EnvironmentProfile, role string, matrixOverrides ...EnvironmentProfile) (ExecutionProfile, error) {
	if role != "solver" && role != "developer" && role != "verifier" {
		return ExecutionProfile{}, envErr(ErrCodeEnvironmentInvalid, "invalid execution role %q", role)
	}
	tNorm, err := taskEnv.Normalized("task environment " + taskEnv.ID)
	if err != nil {
		return ExecutionProfile{}, err
	}
	pNorm, err := productEnv.Normalized("product environment " + productEnv.ID)
	if err != nil {
		return ExecutionProfile{}, err
	}
	var mNorm EnvironmentProfile
	hasMatrix := false
	for _, ov := range matrixOverrides {
		if ov.IsEmpty() {
			continue
		}
		if !hasMatrix {
			if mNorm, err = ov.Normalized("matrix binding"); err != nil {
				return ExecutionProfile{}, err
			}
			hasMatrix = true
		} else {
			if mNorm, err = MergeEnvironmentOverlay(mNorm, ov, "matrix binding"); err != nil {
				return ExecutionProfile{}, err
			}
		}
	}

	// Host-delegated verifiers (official-runner / trusted-native) run the adapter
	// command on the host unless an explicit matrix override moves verifier into docker.
	hostDelegatedVerifier := role == "verifier" && !hasMatrix &&
		(pNorm.Backend == BackendOfficialRunner || pNorm.Backend == BackendTrustedNative) &&
		pNorm.ImageID == "" && pNorm.ImageRef == ""

	var backend string
	if hostDelegatedVerifier {
		backend = pNorm.Backend
	} else {
		if tNorm.Backend != "" && pNorm.Backend != "" && tNorm.Backend != pNorm.Backend && mNorm.Backend == "" {
			return ExecutionProfile{}, envErr(ErrCodeEnvironmentIncompatible,
				"role %s backend %q conflicts with task environment %q backend %q", role, pNorm.Backend, tNorm.ID, tNorm.Backend)
		}
		backend = firstNonEmpty(mNorm.Backend, pNorm.Backend, tNorm.Backend, BackendTrustedNative)
	}

	// Platform compatibility always applies.
	if tNorm.Platform != "" && pNorm.Platform != "" && tNorm.Platform != pNorm.Platform {
		return ExecutionProfile{}, envErr(ErrCodeEnvironmentIncompatible,
			"task environment %q platform %q conflicts with product %q platform %q", tNorm.ID, tNorm.Platform, pNorm.ID, pNorm.Platform)
	}
	if mNorm.Platform != "" {
		if (tNorm.Platform != "" && mNorm.Platform != tNorm.Platform) || (pNorm.Platform != "" && mNorm.Platform != pNorm.Platform) {
			return ExecutionProfile{}, envErr(ErrCodeEnvironmentIncompatible,
				"matrix platform %q conflicts with task/product platform (%q / %q)", mNorm.Platform, tNorm.Platform, pNorm.Platform)
		}
	}
	platform := firstNonEmpty(mNorm.Platform, tNorm.Platform, pNorm.Platform)

	// Entrypoint, Env, WorkDir, User, and Mount compatibility.
	if !hostDelegatedVerifier {
		if len(tNorm.Entrypoint) > 0 && len(pNorm.Entrypoint) > 0 && !slices.Equal(tNorm.Entrypoint, pNorm.Entrypoint) && len(mNorm.Entrypoint) == 0 {
			return ExecutionProfile{}, envErr(ErrCodeEnvironmentIncompatible,
				"task environment %q entrypoint %v conflicts with product %q entrypoint %v", tNorm.ID, tNorm.Entrypoint, pNorm.ID, pNorm.Entrypoint)
		}
		if tNorm.WorkDir != "" && pNorm.WorkDir != "" && tNorm.WorkDir != pNorm.WorkDir && mNorm.WorkDir == "" {
			return ExecutionProfile{}, envErr(ErrCodeEnvironmentIncompatible,
				"task environment %q workdir %q conflicts with product %q workdir %q", tNorm.ID, tNorm.WorkDir, pNorm.ID, pNorm.WorkDir)
		}
		if tNorm.User != "" && pNorm.User != "" && tNorm.User != pNorm.User && mNorm.User == "" {
			return ExecutionProfile{}, envErr(ErrCodeEnvironmentIncompatible,
				"task environment %q user %q conflicts with product %q user %q", tNorm.ID, tNorm.User, pNorm.ID, pNorm.User)
		}
	}

	var mergedEnv map[string]string
	var mergedMounts []EnvironmentMount
	if hostDelegatedVerifier {
		mergedEnv = maps.Clone(pNorm.Env)
		mergedMounts = slices.Clone(pNorm.Mounts)
	} else {
		if mergedEnv, err = mergeEnvStrict(tNorm.Env, pNorm.Env, mNorm.Env, role); err != nil {
			return ExecutionProfile{}, err
		}
		if mergedMounts, err = mergeMountsStrict(tNorm.Mounts, pNorm.Mounts, mNorm.Mounts, role); err != nil {
			return ExecutionProfile{}, err
		}
	}

	ep := ExecutionProfile{
		TaskEnvironment: tNorm.ID,
		Product:         pNorm.ID,
		Role:            role,
		Backend:         backend,
		Platform:        platform,
		Env:             mergedEnv,
		Mounts:          mergedMounts,
	}
	if hostDelegatedVerifier {
		ep.WorkDir = pNorm.WorkDir
		ep.User = pNorm.User
		ep.Entrypoint = slices.Clone(pNorm.Entrypoint)
		return ep, nil
	}

	ep.WorkDir = firstNonEmpty(mNorm.WorkDir, tNorm.WorkDir, pNorm.WorkDir)
	ep.User = firstNonEmpty(mNorm.User, tNorm.User, pNorm.User)
	ep.Entrypoint = firstSlice(mNorm.Entrypoint, pNorm.Entrypoint, tNorm.Entrypoint)

	if backend == BackendDocker {
		if mNorm.ImageID != "" || mNorm.ImageRef != "" {
			if err := ValidateLockedImageID(mNorm.ImageID, mNorm.ImageRef, "matrix "+role); err != nil {
				return ExecutionProfile{}, err
			}
			ep.ImageID, ep.ImageRef = mNorm.ImageID, mNorm.ImageRef
		} else {
			if tNorm.IsContainer() {
				if err := ValidateLockedImageID(tNorm.ImageID, tNorm.ImageRef, "task environment "+tNorm.ID); err != nil {
					return ExecutionProfile{}, err
				}
			}
			if pNorm.IsContainer() {
				if err := ValidateLockedImageID(pNorm.ImageID, pNorm.ImageRef, role+" "+pNorm.ID); err != nil {
					return ExecutionProfile{}, err
				}
			}
			if tNorm.ImageID != "" && pNorm.ImageID != "" && tNorm.ImageID != pNorm.ImageID {
				return ExecutionProfile{}, envErr(ErrCodeEnvironmentIncompatible,
					"task environment %q image %s conflicts with product %q image %s; bind a compatible image in [benchmark.matrix.%s.%s]",
					tNorm.ID, tNorm.ImageID, pNorm.ID, pNorm.ImageID, tNorm.ID, pNorm.ID)
			}
			ep.ImageID = firstNonEmpty(pNorm.ImageID, tNorm.ImageID)
			ep.ImageRef = firstNonEmpty(pNorm.ImageRef, tNorm.ImageRef)
			if err := ValidateLockedImageID(ep.ImageID, ep.ImageRef, role); err != nil {
				return ExecutionProfile{}, err
			}
		}
		if err := ValidateContainerWorkDir(ep.WorkDir); err != nil {
			return ExecutionProfile{}, err
		}
		if err := ValidateContainerUser(ep.User); err != nil {
			return ExecutionProfile{}, err
		}
		ep.ReadOnlyRootFS = true
		ep.Network = "none"
	}
	return ep, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func firstSlice(vals ...[]string) []string {
	for _, v := range vals {
		if len(v) > 0 {
			return slices.Clone(v)
		}
	}
	return nil
}

func firstBoolPtr(vals ...*bool) *bool {
	for _, v := range vals {
		if v != nil {
			b := *v
			return &b
		}
	}
	return nil
}

func mergeEnvStrict(taskEnv, prodEnv, matrixEnv map[string]string, label string) (map[string]string, error) {
	if len(taskEnv) == 0 && len(prodEnv) == 0 && len(matrixEnv) == 0 {
		return nil, nil
	}
	out := map[string]string{}
	for k, v := range taskEnv {
		out[k] = v
	}
	for k, pv := range prodEnv {
		if tv, clash := taskEnv[k]; clash && tv != pv {
			if _, reconciled := matrixEnv[k]; !reconciled {
				return nil, envErr(ErrCodeEnvironmentIncompatible, "%s env %q conflicts between task (%q) and product (%q)", label, k, tv, pv)
			}
		}
		out[k] = pv
	}
	for k, mv := range matrixEnv {
		out[k] = mv
	}
	return out, nil
}

func mergeMountsStrict(taskMounts, prodMounts, matrixMounts []EnvironmentMount, label string) ([]EnvironmentMount, error) {
	if len(taskMounts) == 0 && len(prodMounts) == 0 && len(matrixMounts) == 0 {
		return nil, nil
	}
	matByTarget := map[string]EnvironmentMount{}
	for _, m := range matrixMounts {
		matByTarget[m.Target] = m
	}
	byTarget := map[string]EnvironmentMount{}
	var order []string
	for _, m := range taskMounts {
		byTarget[m.Target] = m
		order = append(order, m.Target)
	}
	for _, pm := range prodMounts {
		if tm, exists := byTarget[pm.Target]; exists && tm != pm {
			if _, reconciled := matByTarget[pm.Target]; !reconciled {
				return nil, envErr(ErrCodeEnvironmentIncompatible, "%s mount target %q conflicts between task and product", label, pm.Target)
			}
		} else if !exists {
			order = append(order, pm.Target)
		}
		byTarget[pm.Target] = pm
	}
	for _, mm := range matrixMounts {
		if _, exists := byTarget[mm.Target]; !exists {
			order = append(order, mm.Target)
		}
		byTarget[mm.Target] = mm
	}
	out := make([]EnvironmentMount, 0, len(order))
	for _, t := range order {
		out = append(out, byTarget[t])
	}
	return out, nil
}

// VerifierConformanceInput supplies project or runtime context to
// ResolveVerifierConformanceEnv so bench check, plan, freeze, compare, score,
// and rescore compute identical ProofKeys and verifier execution profiles.
type VerifierConformanceInput struct {
	Benchmark *ProjectBenchmarkConfig
	Runtime   *RuntimeConfig
	Verifier  *ExecutionProfile
	Samples   []Sample
	ProofDir  string
	Timeout   time.Duration
}

// ResolveVerifierConformanceEnv computes the canonical ConformanceOptions and
// verifier ExecutionProfile for pack under optional project/runtime settings.
func ResolveVerifierConformanceEnv(pack *Pack, inputs ...VerifierConformanceInput) (ConformanceOptions, ExecutionProfile, error) {
	if pack == nil {
		return ConformanceOptions{}, ExecutionProfile{}, errors.New("PACK_INVALID: nil benchmark pack")
	}
	var in VerifierConformanceInput
	for _, item := range inputs {
		if item.Benchmark != nil {
			in.Benchmark = item.Benchmark
		}
		if item.Runtime != nil {
			in.Runtime = item.Runtime
		}
		if item.Verifier != nil {
			in.Verifier = item.Verifier
		}
		if len(item.Samples) > 0 {
			in.Samples = append(in.Samples, item.Samples...)
		}
		if item.ProofDir != "" {
			in.ProofDir = item.ProofDir
		}
		if item.Timeout > 0 {
			in.Timeout = item.Timeout
		}
	}

	var vp ExecutionProfile
	if in.Verifier != nil {
		vp = *in.Verifier
		if vp.Role == "" {
			vp.Role = "verifier"
		}
		if vp.Backend == BackendDocker {
			if err := ValidateLockedImageID(vp.ImageID, vp.ImageRef, "verifier"); err != nil {
				return ConformanceOptions{}, ExecutionProfile{}, err
			}
			if vp.WorkDir == "" {
				vp.WorkDir = "/hb/adapter"
			}
			if vp.User == "" {
				vp.User = "1000:1000"
			}
			if err := ValidateContainerWorkDir(vp.WorkDir); err != nil {
				return ConformanceOptions{}, ExecutionProfile{}, err
			}
			if err := ValidateContainerUser(vp.User); err != nil {
				return ConformanceOptions{}, ExecutionProfile{}, err
			}
		}
		if err := ValidatePlatform(vp.Platform); err != nil {
			return ConformanceOptions{}, ExecutionProfile{}, err
		}
		if err := ValidateEnvironmentVars(vp.Env); err != nil {
			return ConformanceOptions{}, ExecutionProfile{}, err
		}
	} else {
		var roleCfg *RuntimeRoleConfig
		if in.Runtime != nil {
			roleCfg = in.Runtime.Verifier
		}
		var err error
		vp, err = ResolveRoleBaseExecutionProfile("verifier", roleCfg, "/hb/adapter")
		if err != nil {
			return ConformanceOptions{}, ExecutionProfile{}, err
		}
	}

	envMap := make(map[string]string, len(pack.Catalog.Environments))
	for _, envID := range slices.Sorted(maps.Keys(pack.Catalog.Environments)) {
		catEnv, err := ParseCatalogEnvironment(envID, pack.Catalog.Environments[envID])
		if err != nil {
			return ConformanceOptions{}, ExecutionProfile{}, err
		}
		var projEnv EnvironmentProfile
		if in.Benchmark != nil {
			projEnv = in.Benchmark.Environments[envID]
		}
		mergedTaskEnv, err := MergeTaskEnvironment(catEnv, projEnv)
		if err != nil {
			return ConformanceOptions{}, ExecutionProfile{}, err
		}
		verifierMat := map[string]EnvironmentProfile{}
		if in.Benchmark != nil && in.Benchmark.Matrix != nil {
			for key, mb := range in.Benchmark.Matrix[envID] {
				if key == "verifier" {
					ov, ok, mErr := mb.ForRole("verifier")
					if mErr != nil {
						return ConformanceOptions{}, ExecutionProfile{}, mErr
					}
					if ok {
						if ovNorm, nErr := ov.Normalized("matrix." + envID + ".verifier"); nErr != nil {
							return ConformanceOptions{}, ExecutionProfile{}, nErr
						} else {
							verifierMat[key] = ovNorm
						}
					}
				} else if mb.Verifier != nil && !mb.Verifier.IsEmpty() {
					ovNorm, nErr := mb.Verifier.Normalized("matrix." + envID + "." + key + ".verifier")
					if nErr != nil {
						return ConformanceOptions{}, ExecutionProfile{}, nErr
					}
					verifierMat[key] = ovNorm
				}
			}
		}
		if projEnv.IsEmpty() && len(verifierMat) == 0 {
			envMap[envID] = pack.Lock.Environments[envID]
		} else {
			d, dErr := digestOf(map[string]any{
				"catalog":         pack.Lock.Environments[envID],
				"task_env":        mergedTaskEnv,
				"verifier_matrix": verifierMat,
			})
			if dErr != nil {
				return ConformanceOptions{}, ExecutionProfile{}, dErr
			}
			envMap[envID] = d
		}
	}

	vpCopy := vp
	confOpts := ConformanceOptions{
		ProofDir:    in.ProofDir,
		Timeout:     in.Timeout,
		Environment: envMap,
		Samples:     slices.Clone(in.Samples),
		Verifier:    &vpCopy,
	}
	return confOpts, vp, nil
}

// ResolveRoleBaseExecutionProfile validates and builds the standalone role
// ExecutionProfile from [runtime.<role>] (e.g. for verifier or developer).
func ResolveRoleBaseExecutionProfile(role string, cfg *RuntimeRoleConfig, defaultWorkDir string) (ExecutionProfile, error) {
	backend := BackendTrustedNative
	if cfg != nil && cfg.Backend != "" {
		backend = cfg.Backend
	}
	ep := ExecutionProfile{Role: role, Backend: backend}
	if cfg == nil {
		return ep, nil
	}
	ep.CPUs = cfg.CPUs
	ep.MemoryMiB = cfg.MemoryMiB
	ep.PIDs = cfg.PIDs
	ep.Platform = cfg.Platform
	ep.WorkDir = cfg.WorkDir
	ep.User = cfg.User
	ep.Entrypoint = slices.Clone(cfg.Entrypoint)
	if len(cfg.Env) > 0 {
		ep.Env = maps.Clone(cfg.Env)
	}
	if err := ValidatePlatform(ep.Platform); err != nil {
		return ExecutionProfile{}, err
	}
	if len(ep.Entrypoint) > 0 && strings.TrimSpace(ep.Entrypoint[0]) == "" {
		return ExecutionProfile{}, envErr(ErrCodeEnvironmentInvalid, "runtime.%s.entrypoint[0] must not be empty", role)
	}
	if err := ValidateEnvironmentVars(ep.Env); err != nil {
		return ExecutionProfile{}, err
	}
	if ep.WorkDir != "" {
		if err := ValidateContainerWorkDir(ep.WorkDir); err != nil {
			return ExecutionProfile{}, err
		}
	}
	if ep.User != "" {
		if err := ValidateContainerUser(ep.User); err != nil {
			return ExecutionProfile{}, err
		}
	}
	if backend == BackendDocker {
		prof := EnvironmentProfile{
			ID:         role,
			Backend:    BackendDocker,
			Image:      cfg.Image,
			ImageRef:   cfg.ImageRef,
			ImageID:    cfg.ImageID,
			Platform:   cfg.Platform,
			WorkDir:    cfg.WorkDir,
			User:       cfg.User,
			Entrypoint: cfg.Entrypoint,
			Env:        cfg.Env,
			Network:    cfg.Network,
		}
		norm, err := prof.Normalized("runtime." + role)
		if err != nil {
			return ExecutionProfile{}, err
		}
		if err := ValidateLockedImageID(norm.ImageID, norm.ImageRef, "runtime."+role); err != nil {
			return ExecutionProfile{}, err
		}
		ep.ImageID = norm.ImageID
		ep.ImageRef = norm.ImageRef
		if ep.WorkDir == "" {
			ep.WorkDir = defaultWorkDir
		}
		if ep.User == "" {
			ep.User = "1000:1000"
		}
		if err := ValidateContainerWorkDir(ep.WorkDir); err != nil {
			return ExecutionProfile{}, err
		}
		if err := ValidateContainerUser(ep.User); err != nil {
			return ExecutionProfile{}, err
		}
		ep.ReadOnlyRootFS = true
		ep.Network = "none"
	}
	return ep, nil
}
