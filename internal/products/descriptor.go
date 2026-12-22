package products

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

//go:embed adapters
var adapters embed.FS

// Setting is one researcher-fixed solver setting a product accepts, and where
// the gateway observes it in each model request.
type Setting struct {
	Values      []string `json:"values,omitempty"`
	Type        string   `json:"type,omitempty"`
	RequestPath string   `json:"request_path"`
}

// Descriptor describes a built-in product without container paths.
type Descriptor struct {
	Name      string
	Harness   string // initial harness folder inside the embedded adapter
	Developer bool   // the product can run as the development agent
	API       string // model wire format: "messages" or "responses"
	Program   string // the product's program, relative to its runtime folder
	Version   []string
	Settings  map[string]Setting
}

// AdapterPrefix marks an adapter reference to an embedded product, used where
// the Python package directory runtime/lib/python3.13/.../products/NAME was.
const AdapterPrefix = "@builtin/"

// Names lists the built-in products in sorted order.
func Names() []string {
	entries, err := adapters.ReadDir("adapters")
	if err != nil {
		return nil
	}
	names := []string{}
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	return names
}

// Builtin reports whether name is an embedded product.
func Builtin(name string) bool {
	return slices.Contains(Names(), name)
}

// AdapterRef is the adapter reference of built-in product name.
func AdapterRef(name string) (string, bool) {
	if !Builtin(name) {
		return "", false
	}
	return AdapterPrefix + name, true
}

// FromAdapter resolves an adapter reference made by [AdapterRef].
func FromAdapter(adapter string) (Descriptor, bool) {
	name, ok := strings.CutPrefix(adapter, AdapterPrefix)
	if !ok {
		return Descriptor{}, false
	}
	d, err := Lookup(name)
	return d, err == nil
}

// Lookup returns the descriptor of built-in product name.
func Lookup(name string) (Descriptor, error) {
	if !Builtin(name) {
		return Descriptor{}, fmt.Errorf("unknown product %q; built-in products: %s", name, strings.Join(Names(), ", "))
	}
	raw, err := adapters.ReadFile("adapters/" + name + "/product.json")
	if err != nil {
		return Descriptor{}, err
	}
	return parseDescriptor(name, raw)
}

// DeveloperProducts lists the built-in products that can be development agents.
func DeveloperProducts() []string {
	names := []string{}
	for _, name := range Names() {
		if d, err := Lookup(name); err == nil && d.Developer {
			names = append(names, name)
		}
	}
	return names
}

func parseDescriptor(name string, raw []byte) (Descriptor, error) {
	var doc struct {
		Name      string             `json:"name"`
		Harness   string             `json:"harness"`
		Developer bool               `json:"developer"`
		API       string             `json:"api"`
		Version   []string           `json:"version_command"`
		Settings  map[string]Setting `json:"settings"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return Descriptor{}, fmt.Errorf("product %s: invalid descriptor", name)
	}
	bad := func(what string) error { return fmt.Errorf("product %s: invalid descriptor %s", name, what) }
	if doc.Name != name {
		return Descriptor{}, bad("name")
	}
	if doc.Harness == "" || !fs.ValidPath(doc.Harness) {
		return Descriptor{}, bad("harness")
	}
	if doc.API == "" {
		doc.API = "messages"
	}
	if doc.API != "messages" && doc.API != "responses" {
		return Descriptor{}, bad("api")
	}
	if len(doc.Version) == 0 || !fs.ValidPath(doc.Version[0]) || doc.Version[0] == "." {
		return Descriptor{}, bad("version_command")
	}
	if doc.Settings == nil {
		return Descriptor{}, bad("settings")
	}
	for _, s := range doc.Settings {
		if s.RequestPath == "" || (s.Type != "positive_integer" && (s.Type != "" || len(s.Values) == 0)) {
			return Descriptor{}, bad("settings")
		}
	}
	return Descriptor{Name: name, Harness: doc.Harness, Developer: doc.Developer, API: doc.API,
		Program: doc.Version[0], Version: doc.Version, Settings: doc.Settings}, nil
}

// HarnessFS is the initial harness of built-in product name.
func HarnessFS(name string) (fs.FS, error) {
	d, err := Lookup(name)
	if err != nil {
		return nil, err
	}
	return fs.Sub(adapters, path.Join("adapters", name, d.Harness))
}

// WriteHarness writes the initial harness of product name into dest, which is
// created if needed. Existing files are never replaced; start is executable.
func WriteHarness(name, dest string) error {
	src, err := HarnessFS(name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	return fs.WalkDir(src, ".", func(rel string, entry fs.DirEntry, err error) error {
		if err != nil || rel == "." {
			return err
		}
		target := filepath.Join(dest, filepath.FromSlash(rel))
		if entry.IsDir() {
			return os.Mkdir(target, 0o755)
		}
		data, err := fs.ReadFile(src, rel)
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if rel == "start" {
			mode = 0o755
		}
		return writeNew(target, data, mode)
	})
}

func writeNew(target string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(target, mode)
	}
	if err != nil {
		return errors.Join(err, os.Remove(target))
	}
	return nil
}
