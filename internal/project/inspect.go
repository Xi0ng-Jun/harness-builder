package project

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"harness-builder/internal/identity"
	"harness-builder/internal/site"
)

type Inspection struct {
	Discover        bool
	Scripts, Tables []string
}

var fieldName = regexp.MustCompile(`^[\p{L}\p{Nl}_][\p{L}\p{Nl}\p{Mn}\p{Mc}\p{Nd}\p{Pc}]*$`)
var badColumns = errors.New("Expected a header or JSON object with unique field names. Confirm the schema manually.")

func columns(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// Bound even a single unterminated line of four-byte UTF-8 characters.
	r := bufio.NewReader(io.LimitReader(f, 4*65537+3))
	line, err := r.ReadBytes('\n')
	line = bytes.TrimPrefix(line, []byte{0xef, 0xbb, 0xbf})
	if err != nil && err != io.EOF || !utf8.Valid(line) || utf8.RuneCount(line) > 65536 {
		return nil, badColumns
	}
	var names []string
	if strings.EqualFold(filepath.Ext(path), ".csv") {
		names, err = csv.NewReader(bytes.NewReader(line)).Read()
		if err != nil {
			return nil, badColumns
		}
	} else {
		if _, err = identity.Decode(line); err != nil {
			return nil, badColumns
		}
		d := json.NewDecoder(bytes.NewReader(line))
		if start, e := d.Token(); e != nil || start != json.Delim('{') {
			return nil, badColumns
		}
		var discard json.RawMessage
		for d.More() {
			key, e := d.Token()
			if e != nil || d.Decode(&discard) != nil {
				return nil, badColumns
			}
			names = append(names, key.(string))
		}
	}
	if len(names) == 0 {
		return nil, badColumns
	}
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] || !fieldName.MatchString(name) {
			return nil, badColumns
		}
		seen[name] = true
	}
	return names, nil
}

func (o Inspection) details(root string, result Object) error {
	inv := inventory{remaining: 2000, scripts: []string{}, docs: []string{}, tables: []string{}}
	if err := inv.visit(root, "", 0); err != nil {
		return err
	}
	trees := []Object{}
	for _, tree := range inv.trees {
		trees = append(trees, Object{"path": tree.path, "practice": tree.practice, "exam": tree.exam})
	}
	result["discovery"] = Object{"scripts": inv.scripts, "tables": inv.tables, "documents": inv.docs, "trees": trees, "truncated": inv.truncated}
	interfaces, headers := Object{}, Object{}
	refused := errors.New("Select a listed, unlinked file. Scripts and descriptions must be at most 1 MiB.")
	for _, name := range o.Scripts {
		if !slices.Contains(inv.scripts, name) || filepath.Ext(name) != ".py" {
			return refused
		}
		if st, err := os.Lstat(filepath.Join(root, name)); err != nil || st.Size() > 1<<20 {
			return refused
		}
		info, _, err := inspectProgram(root, name)
		if err != nil {
			return err
		}
		interfaces[name] = Object{"arguments": info.Arguments, "env": info.aliases()}
	}
	for _, name := range o.Tables {
		if !slices.Contains(inv.tables, name) {
			return refused
		}
		path, err := safePath(root, name, false, true)
		if err != nil {
			return refused
		}
		headers[name], err = columns(path)
		if err != nil {
			return err
		}
	}
	result["interfaces"], result["columns"] = interfaces, headers
	return nil
}

func (o Inspection) Inspect(root, given, version string, end int64) (Object, error) {
	files, err := visible(root)
	if err != nil {
		return nil, err
	}
	names := map[string][]string{"scripts": {}, "tables": {}, "documents": {}, "folders": {}}
	for _, item := range files {
		name := item.Name()
		if slices.Contains([]string{"state", "output", "task-check", "scenario"}, name) {
			continue
		}
		if item.IsDir() {
			names["folders"] = append(names["folders"], name)
			continue
		}
		if !item.Type().IsRegular() {
			continue
		}
		switch strings.ToLower(filepath.Ext(name)) {
		case ".py", ".sh", ".js", ".ts":
			names["scripts"] = append(names["scripts"], name)
		case ".csv", ".jsonl":
			names["tables"] = append(names["tables"], name)
		case ".md", ".txt":
			names["documents"] = append(names["documents"], name)
		}
	}
	path, found, err := site.Find(root, given, false)
	if err != nil {
		return nil, err
	}
	result := response()
	delete(result, "created")
	result["schema_version"], result["stage"], result["version"], result["inventory"] = 1, "start", version, names
	result["site"], result["deadline"] = nil, nil
	if end != 0 {
		result["deadline"] = end
	}
	action, command := "prepare", "prepare"
	var station *site.Site
	if found {
		station, err = site.Load(path)
		if err != nil {
			return nil, err
		}
		products := Object{}
		for name, item := range station.Products {
			if !slices.Contains([]string{"claude-code", "codex", "dsh"}, name) {
				continue
			}
			products[name] = "available"
			if item.Check() != nil {
				products[name] = "check"
			}
		}
		result["site"], result["default_model"], result["products"] = path, station.Raw["default_model"], products
		action, command = "inspect", "connect"
		if _, err := os.Stat(filepath.Join(root, "project.toml")); err == nil {
			action, command = "plan", "plan"
		}
	}
	result["model_service"] = station.ModelStatus(end != 0)
	if o.Discover || len(o.Tables)+len(o.Scripts) > 0 {
		if err = o.details(root, result); err != nil {
			return nil, err
		}
	}
	prefix := []string{"hb-host"}
	if given != "" {
		prefix = append(prefix, "--site", given)
	}
	result["next_action"], result["next_command"] = action, append(prefix, "--json", command)
	result["guide_command"] = []string{"hb-host", "--json", "guide"}
	result["decisions"] = []string{"fixed scoring rule and examples", "public vs reserved cases", "editable files and materials", "model, limits and authorization"}
	return result, nil
}
