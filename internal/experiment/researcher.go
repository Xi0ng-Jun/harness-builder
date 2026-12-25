package experiment

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"harness-builder/internal/configfile"
)

type researcherState struct {
	selected                     string
	versions                     map[string]Object
	ordered, reviews, experience []any
}

func (d *developer) researchers() (*researcherState, error) {
	r := &researcherState{selected: "r0", versions: map[string]Object{}, ordered: []any{}, reviews: []any{}, experience: []any{}}
	err := d.history(func(kind string, seq int, data Object) error {
		v := practiceText(data, "version")
		switch kind {
		case "researcher_saved":
			if !researcherName.MatchString(v) || r.versions[v] != nil || len(practiceText(data, "hash")) != 64 || len(r.versions) == 0 && v != "r0" {
				return errors.New("invalid researcher history")
			}
			r.versions[v] = data
			r.ordered = append(r.ordered, data)
		case "researcher_selected":
			if r.versions[v] == nil || data["hash"] != r.versions[v]["hash"] || data["previous"] != r.selected {
				return errors.New("invalid researcher selection")
			}
			r.selected = v
		case "experience_saved":
			r.experience = append(r.experience, data)
		case "experience_reviewed":
			data["record"] = seq
			r.reviews = append(r.reviews, data)
		}
		return nil
	})
	return r, err
}

func (d *developer) researcherPath(v string) string {
	return filepath.Join(d.State, "researcher/versions", v)
}

func (d *developer) prepareResearcher() error {
	if _, err := ensure(d.workspace, "researcher"); err != nil {
		return err
	}
	r, err := d.researchers()
	if err != nil {
		return err
	}
	if len(r.versions) == 0 {
		source, note := "", "original developer"
		inherited := filepath.Join(d.State, "frozen/assets/researcher")
		if info, ierr := os.Lstat(inherited); ierr == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			source, note = inherited, "inherited researcher"
		} else {
			stock, serr := ensure(d.dir, "stock")
			if serr != nil {
				return serr
			}
			source = stock
		}
		meta, err := d.saveResearcher(r, source, note)
		if err != nil {
			return err
		}
		r.versions["r0"] = meta
	}
	d.researcher = r.selected
	d.guide, err = verifyResearcher(d.State, r.versions[r.selected])
	return err
}

func (d *developer) saveResearcher(r *researcherState, source, note string) (Object, error) {
	hash, _, err := researcherTree(source)
	if err != nil {
		return nil, err
	}
	for _, meta := range r.versions {
		if meta["hash"] == hash {
			_, err := verifyResearcher(d.State, meta)
			return meta, err
		}
	}
	parent, err := ensure(d.State, "researcher/versions")
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(parent, ".incoming-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	if err = os.CopyFS(tmp, os.DirFS(source)); err != nil {
		return nil, err
	}
	if got, _, err := researcherTree(tmp); err != nil || got != hash {
		return nil, errors.New("researcher draft changed while saving")
	}
	var v, path string
	for n := len(r.versions); ; n++ {
		v = fmt.Sprintf("r%d", n)
		path = d.researcherPath(v)
		if r.versions[v] != nil {
			continue
		}
		_, dirErr := os.Lstat(path)
		_, metaErr := os.Lstat(path + ".json")
		if errors.Is(dirErr, os.ErrNotExist) && errors.Is(metaErr, os.ErrNotExist) {
			break
		}
		if n == 0 || dirErr != nil && !errors.Is(dirErr, os.ErrNotExist) || metaErr != nil && !errors.Is(metaErr, os.ErrNotExist) {
			return nil, errors.New("cannot reserve researcher version; check unrecorded files")
		}
	}
	if err = os.Rename(tmp, path); err != nil {
		return nil, err
	}
	if err = seal(path); err != nil {
		return nil, err
	}
	meta := Object{"version": v, "hash": hash, "created": time.Now().UTC().Format(stamp), "note": note}
	if err = store(path+".json", meta); err != nil {
		return nil, err
	}
	if _, err = verifyResearcher(d.State, meta); err != nil {
		return nil, err
	}
	return meta, d.append(event{"researcher_saved", meta})
}

func (d *developer) selection(r *researcherState, version, reason string) (Object, error) {
	meta := r.versions[version]
	if meta == nil {
		return nil, errors.New("unknown researcher version")
	}
	if _, err := verifyResearcher(d.State, meta); err != nil {
		return nil, err
	}
	return Object{"version": version, "hash": meta["hash"], "reason": reason, "previous": r.selected}, nil
}

func (d *developer) researcherAction(action string, args Object) (Object, error) {
	r, err := d.researchers()
	if err != nil {
		return nil, err
	}
	version := practiceText(args, "version")
	switch action {
	case "list":
		if len(args) != 1 {
			break
		}
		slices.Reverse(r.reviews)
		return Object{"selected": r.selected, "versions": r.ordered, "reviews": r.reviews[:min(20, len(r.reviews))], "experience": r.experience}, nil
	case "save":
		draft := filepath.Join(d.workspace, "researcher")
		if raw, ok := args["guide"]; ok {
			text, ok := raw.(string)
			if len(args) != 2 || !ok || len(text) > 32768 || !utf8.ValidString(text) {
				break
			}
			if _, _, err := researcherTree(draft); err != nil {
				return nil, err
			}
			if err := configfile.Replace(filepath.Join(draft, "GUIDE.md"), []byte(text)); err != nil {
				return nil, err
			}
		} else if len(args) != 1 {
			break
		}
		return d.saveResearcher(r, draft, "")
	case "use":
		if len(args) != 2 {
			break
		}
		row, err := d.selection(r, version, "requested")
		if err != nil {
			return nil, err
		}
		return row, d.begin(event{"researcher_selected", row})
	case "diff":
		left, right := practiceText(args, "left"), practiceText(args, "right")
		if len(args) != 3 || r.versions[left] == nil || r.versions[right] == nil {
			break
		}
		for _, v := range []string{left, right} {
			if _, err := verifyResearcher(d.State, r.versions[v]); err != nil {
				return nil, err
			}
		}
		return versionDiff(d.researcherPath(left), d.researcherPath(right))
	case "restore":
		to := practiceText(args, "to")
		if len(args) != 3 || r.versions[version] == nil || !strings.HasPrefix(filepath.Clean(to), "candidates/") {
			break
		}
		if _, err := verifyResearcher(d.State, r.versions[version]); err != nil {
			return nil, err
		}
		hash := practiceText(r.versions[version], "hash")
		if err := restoreCandidate(d.researcherPath(version), d.workspace, to, hash); err != nil {
			return nil, err
		}
		row := Object{"version": version, "hash": hash, "to": filepath.Clean(to)}
		return row, d.append(event{"researcher_restored", row})
	}
	return nil, errors.New("invalid researcher action or arguments")
}

func (d *developer) rollback(code int, timedOut bool, requests int64) (Object, error) {
	if d.researcher == "" || d.researcher == "r0" || timedOut || code == 0 && requests > 0 {
		return nil, nil
	}
	r, err := d.researchers()
	if err != nil || r.selected != d.researcher {
		return nil, err
	}
	return d.selection(r, "r0", "failed developer launch or no model activity")
}
