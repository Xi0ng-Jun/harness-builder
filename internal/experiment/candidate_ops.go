package experiment

import (
	"errors"
	"path/filepath"
	"strings"
)

func (d *developer) savedMeta(version string) (Object, error) {
	if !versionName.MatchString(version) {
		return nil, errors.New("expected a saved version")
	}
	var meta Object
	err := d.history(func(kind string, _ int, data Object) error {
		if kind == "harness_saved" && data["version"] == version {
			meta = data
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, errors.New("unknown saved version")
	}
	if got, err := d.candidate(d.versionPath(version)); err != nil || got != meta["hash"] {
		return nil, errors.New("saved version changed")
	}
	return meta, nil
}

func (d *developer) selectCandidate(args Object) (string, string, error) {
	if _, present := args["version"]; present {
		if _, folder := args["harness"]; folder {
			return "", "", errors.New("give a version or a harness folder, not both")
		}
		version := practiceText(args, "version")
		meta, err := d.savedMeta(version)
		return version, practiceText(meta, "hash"), err
	}
	if name, present := args["harness"]; present && name != "harness" {
		folder, _ := name.(string)
		if !filepath.IsLocal(folder) || filepath.Clean(folder) != folder || !strings.HasPrefix(folder, "candidates/") || (d.Plan.Method["name"] != "research-v1" && d.Plan.Method["name"] != "research-v2") {
			return "", "", errors.New("unexpected workspace path")
		}
		return d.saveTree(filepath.Join(d.workspace, folder), "from workspace "+filepath.Base(folder))
	}
	return d.saveCandidate("from workspace harness")
}

func (d *developer) inspectVersions(op string, args Object) (Object, error) {
	if len(args) != 2 {
		return nil, errors.New("expected two version operation arguments")
	}
	if op == "restore" {
		version, to := practiceText(args, "version"), practiceText(args, "to")
		meta, err := d.savedMeta(version)
		if err != nil {
			return nil, err
		}
		hash := practiceText(meta, "hash")
		if err = restoreCandidate(d.versionPath(version), d.workspace, to, hash); err != nil {
			return nil, err
		}
		row := Object{"version": version, "hash": hash, "to": filepath.Clean(to)}
		return row, d.append(event{"version_restored", row})
	}
	left, right := practiceText(args, "left"), practiceText(args, "right")
	for _, version := range []string{left, right} {
		if _, err := d.savedMeta(version); err != nil {
			return nil, err
		}
	}
	if op == "diff" {
		return versionDiff(d.versionPath(left), d.versionPath(right))
	}
	p, err := d.practiceHistory()
	if err != nil {
		return nil, err
	}
	return p.compare(d.Plan.Project.Tasks.Practice, left, right, d.Plan.Method["name"] == "research-v2"), nil
}
