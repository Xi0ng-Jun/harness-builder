package plan

import (
	"fmt"
	"io/fs"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
	"harness-builder/internal/identity"
)

var methodTemplates = map[string][]string{
	"default":     {"brief.md"},
	"research-v1": {"brief.md", "progress.md"},
	"research-v2": {"brief.md", "progress.md", "engineering.md", "researcher.md"},
}

var methodNames = []string{"default", "research-v1", "research-v2"}

func readMethodText(resources fs.FS, path string) (string, error) {
	raw, err := fs.ReadFile(resources, path)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(raw) {
		return "", fmt.Errorf("%s: invalid UTF-8", path)
	}
	return strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(string(raw)), nil
}

func pythonSpace(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

func blankTemplate(text string) bool {
	return strings.TrimFunc(text, pythonSpace) == ""
}

// LoadMethod loads a packaged research method from a filesystem already rooted
// at that method's folder. Its identity covers only the static resources.
func LoadMethod(resources fs.FS, name string) (Object, error) {
	files, ok := methodTemplates[name]
	if !ok {
		return nil, fmt.Errorf("unknown developer method %q; available: %s", name, strings.Join(methodNames, ", "))
	}
	raw, err := readMethodText(resources, "method.toml")
	if err != nil {
		return nil, fmt.Errorf("developer method %q: %w", name, err)
	}
	var config Object
	if err = toml.Unmarshal([]byte(raw), &config); err != nil {
		return nil, fmt.Errorf("developer method %q: %w", name, err)
	}
	templates := Object{}
	for _, file := range files {
		text, err := readMethodText(resources, file)
		if err != nil {
			return nil, fmt.Errorf("developer method %q: %w", name, err)
		}
		templates[file] = text
	}
	tools, list := config["tools"].([]any)
	protocol, integer := config["protocol"].(int64)
	valid := len(config) == 2 && integer && protocol == 1 && list && len(tools) > 0
	seen := make(map[string]bool, len(tools))
	if valid {
		for _, tool := range tools {
			text, ok := tool.(string)
			if !ok || text == "" || seen[text] {
				valid = false
				break
			}
			seen[text] = true
		}
	}
	if valid {
		for _, text := range templates {
			if blankTemplate(text.(string)) {
				valid = false
				break
			}
		}
	}
	if !valid {
		return nil, fmt.Errorf("invalid developer method resources in %s", name)
	}
	data := Object{"name": name, "templates": templates}
	for key, value := range config {
		data[key] = value
	}
	id, err := identity.Digest(data)
	if err != nil {
		return nil, err
	}
	data["method_id"] = id
	return data, nil
}
