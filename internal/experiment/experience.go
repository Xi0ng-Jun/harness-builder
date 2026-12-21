package experiment

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
	"harness-builder/internal/knowledge"
	"harness-builder/internal/ledger"
)

func Experience(state, version string) (Object, error) { return knowledge.Inspect(state, version) }

func experienceText(args Object, key string, limit int) (string, error) {
	s, ok := args[key].(string)
	if !ok || strings.TrimSpace(s) == "" || strings.ContainsRune(s, 0) || utf8.RuneCountInString(s) > limit {
		return "", fmt.Errorf("Provide %s (1..%d characters)", key, limit)
	}
	return strings.TrimSpace(s), nil
}

func (d *developer) researchAction(args Object) (Object, error) {
	action, _ := args["action"].(string)
	var keys []string
	switch action {
	case "share":
		keys = []string{"action", "note", "scope", "recheck", "sources"}
	case "review":
		keys = []string{"action", "material", "decision", "why", "sources"}
	default:
		return nil, errors.New("unsupported researcher action")
	}
	for key := range args {
		if !slices.Contains(keys, key) {
			return nil, errors.New("unexpected researcher arguments")
		}
	}
	sources := []any{}
	if ids, ok := args["sources"]; ok {
		var err error
		sources, err = d.experienceSources(ids)
		if err != nil {
			return nil, err
		}
	}
	if action == "review" {
		return d.reviewExperience(args, sources)
	}
	return d.shareExperience(args, sources)
}

// Only copy the developer-selected directory or a single note. Source IDs and
// private review rationale belong to the ledger, not to the inherited files.
func (d *developer) shareExperience(args Object, sources []any) (Object, error) {
	parent, err := ensure(d.State, "knowledge/versions")
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(parent, ".incoming-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	_, note := args["note"]
	_, scope := args["scope"]
	_, recheck := args["recheck"]
	if note || scope || recheck {
		if len(sources) == 0 {
			return nil, errors.New("a standalone note needs practice sources")
		}
		body, err := experienceText(args, "note", 1800)
		if err != nil {
			return nil, err
		}
		where, err := experienceText(args, "scope", 500)
		if err != nil {
			return nil, err
		}
		when, err := experienceText(args, "recheck", 500)
		if err != nil {
			return nil, err
		}
		text := fmt.Sprintf("# Observation\n\n%s\n\n## Scope\n\n%s\n\n## Recheck when\n\n%s\n", body, where, when)
		if err = configfile.Create(filepath.Join(tmp, "GUIDE.md"), []byte(text)); err != nil {
			return nil, err
		}
	} else {
		draft := filepath.Join(d.workspace, "experience")
		if real, err := filepath.EvalSymlinks(draft); err != nil || real != draft {
			return nil, errors.New("invalid experience directory")
		}
		if _, err = knowledge.Inventory(draft); err != nil {
			return nil, err
		}
		if err = os.CopyFS(tmp, os.DirFS(draft)); err != nil {
			return nil, err
		}
	}
	files, err := knowledge.Inventory(tmp)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		base := strings.ToLower(filepath.Base(file["path"].(string)))
		if strings.HasPrefix(base, ".env.") || slices.Contains([]string{".env", "site.toml", "credentials.json", "id_rsa", "id_ed25519"}, base) {
			return nil, errors.New("exclude credential files from experience")
		}
	}
	hash, err := identity.Tree(tmp)
	if err != nil {
		return nil, err
	}
	var meta Object
	cited := false
	want, err := identity.Digest(sources)
	if err != nil {
		return nil, err
	}
	err = d.history(func(kind string, _ int, row Object) error {
		if row["hash"] != hash {
			return nil
		}
		if kind == "experience_saved" {
			meta = row
		}
		if kind == "experience_cited" && meta != nil && row["version"] == meta["version"] {
			id, err := identity.Digest(row["sources"])
			if err != nil {
				return err
			}
			cited = cited || id == want
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var events []event
	if meta == nil {
		entries, err := os.ReadDir(parent)
		if err != nil {
			return nil, err
		}
		n := 0
		for _, e := range entries {
			id := strings.TrimSuffix(e.Name(), ".json")
			if !strings.HasPrefix(id, "e") {
				continue
			}
			if i, err := strconv.Atoi(id[1:]); err == nil {
				n = max(n, i+1)
			}
		}
		v := "e" + strconv.Itoa(n)
		dest := filepath.Join(parent, v)
		if err = os.Rename(tmp, dest); err != nil {
			return nil, err
		}
		if err = seal(dest); err != nil {
			return nil, err
		}
		meta = Object{"version": v, "hash": hash, "created": time.Now().UTC().Format(stamp), "note": ""}
		if err = store(dest+".json", meta); err != nil {
			return nil, err
		}
		events = append(events, event{"experience_saved", meta})
	}
	if _, err = knowledge.Verify(d.State, meta); err != nil {
		return nil, err
	}
	if len(sources) > 0 && !cited {
		events = append(events, event{"experience_cited", Object{"version": meta["version"], "hash": hash, "sources": sources}})
	}
	if len(events) > 0 {
		d.admit.Lock()
		defer d.admit.Unlock()
		if d.stopping.Err() != nil {
			return nil, ErrStopped
		}
		if err = d.ctx.Err(); err != nil {
			return nil, err
		}
		if err = d.append(events...); err != nil {
			return nil, err
		}
	}
	return meta, nil
}

func (d *developer) reviewExperience(args Object, sources []any) (Object, error) {
	decision, _ := args["decision"].(string)
	if !slices.Contains([]string{"use", "adapt", "set-aside", "unsure"}, decision) {
		return nil, errors.New("Choose use, adapt, set-aside or unsure")
	}
	why, err := experienceText(args, "why", 500)
	if err != nil {
		return nil, err
	}
	id, _ := args["material"].(string)
	i, err := strconv.Atoi(id)
	files := d.Plan.Inputs["material_files"].([]any)
	if err != nil || i < 0 || i >= len(files) || fmt.Sprintf("%06d", i) != id {
		return nil, errors.New("choose an existing material folder")
	}
	item := files[i].(Object)
	path := filepath.Join(d.materials, id, item["name"].(string))
	if real, err := filepath.EvalSymlinks(path); err != nil || real != path {
		return nil, errors.New("invalid material folder")
	}
	if hash, err := identity.Tree(path); err != nil || hash != item["hash"] {
		return nil, errors.New("registered material changed")
	}
	row := Object{"material": id, "hash": item["hash"], "decision": decision, "why": why, "sources": sources}
	raw, err := identity.Canonical(row)
	if err != nil {
		return nil, err
	}
	d.admit.Lock()
	defer d.admit.Unlock()
	if d.stopping.Err() != nil {
		return nil, ErrStopped
	}
	if err = d.ctx.Err(); err != nil {
		return nil, err
	}
	lines, err := ledger.Append(d.Log, []ledger.Entry{{Kind: "experience_reviewed", Data: raw}})
	if err != nil {
		return nil, err
	}
	var record ledger.Record
	if err = json.Unmarshal(lines, &record); err != nil {
		return nil, err
	}
	row["record"] = record.Seq
	return row, nil
}
