// Package productinstall installs built-in agent product runtimes on the host
// without Docker.
package productinstall

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

const (
	// ReceiptFile is written inside every installed runtime directory.
	ReceiptFile = "product-install.json"

	// SourceEnv configures a default offline source directory for installs.
	SourceEnv = "HB_PRODUCT_SOURCE_DIR"

	// Pinned package specs and versions matching Python product_install.py.
	ClaudeCodePackage = "@anthropic-ai/claude-code@2.1.302"
	ClaudeCodeVersion = "2.1.302"

	CodexPackage = "@openai/codex@0.169.0"
	CodexVersion = "0.169.0"

	DSHPackage = "@deepseek-ai/dsh@0.2.2-rc.3"
	DSHVersion = "0.2.2-rc.3"
	DSHTGZ     = "deepseek-ai-dsh-0.2.2-rc.3.tgz"
	DSHSRI     = "S+4oUYVKWuc1SCMMp1mpUa2llxVy0o9gIgp7TDg/Ea7PuvXVkAfnykqSH1/oDXVB+y5VzEm0QIJulo1LIB3qRg=="
)

// Spec describes a pinned built-in product runtime.
type Spec struct {
	Name    string
	Package string
	Version string
	TGZ     string
	SRI     string // Optional base64 SHA-512 integrity digest for the pinned tarball.
}

var pinned = map[string]Spec{
	"claude-code": {
		Name:    "claude-code",
		Package: ClaudeCodePackage,
		Version: ClaudeCodeVersion,
	},
	"codex": {
		Name:    "codex",
		Package: CodexPackage,
		Version: CodexVersion,
	},
	"dsh": {
		Name:    "dsh",
		Package: DSHPackage,
		Version: DSHVersion,
		TGZ:     DSHTGZ,
		SRI:     DSHSRI,
	},
}

// Names returns supported built-in product names in sorted order.
func Names() []string {
	out := make([]string, 0, len(pinned))
	for k := range pinned {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Lookup returns the pinned spec for product name.
func Lookup(name string) (Spec, error) {
	spec, ok := pinned[name]
	if !ok {
		return Spec{}, fmt.Errorf(
			"unknown built-in product %q; built-in products: %s; "+
				"for another product, prepare its runtime folder yourself and set "+
				"[products.%s] path = \"<runtime folder>\" and adapter = \"<product description folder>\" in site.toml",
			name, strings.Join(Names(), ", "), name,
		)
	}
	return spec, nil
}

// SiteTOML formats the site.toml snippet registering product name at dest.
func SiteTOML(name, dest string) string {
	return fmt.Sprintf("[products.%s]\npath = %s", name, strconv.Quote(dest))
}

// Options configures a single Docker-free product installation.
type Options struct {
	Product          string
	Dest             string
	FromDir          string // Offline local source dir; falls back to $HB_PRODUCT_SOURCE_DIR.
	SHA256           string // Optional expected hex SHA-256 for a source tarball.
	Env              []string
	Stream           io.Writer // Optional streamed output sink (scrubbed).
	NPM              string    // Optional override for npm executable name/path.
	Node             string    // Optional override for node executable name/path.
	SkipVersionCheck bool      // Skip offline ProbeVersion self-check when true.
}

// Receipt records the verified installation metadata stored in product-install.json.
type Receipt struct {
	Product         string `json:"product"`
	Package         string `json:"package"`
	Version         string `json:"version"`
	DetectedVersion string `json:"detected_version,omitempty"`
	Source          string `json:"source"`
	Dest            string `json:"dest"`
	Executable      string `json:"executable"`
	SourceDir       string `json:"source_dir,omitempty"`
	LauncherSHA256  string `json:"launcher_sha256"`
	InstalledAt     string `json:"installed_at"`
	UpdatedAt       string `json:"updated_at"`
	SiteTOML        string `json:"site_toml"`
	Reused          bool   `json:"reused,omitempty"`
}
