// Package configfile publishes complete, private configuration files.
package configfile

import (
	"errors"
	"os"
	"path/filepath"
)

// Create never replaces an existing path, even if another process won a race.
func Create(path string, raw []byte) error {
	return publish(path, raw, os.Link)
}

// Replace atomically advances a checkpoint after its dependencies are synced.
func Replace(path string, raw []byte) error {
	return publish(path, raw, os.Rename)
}

func publish(path string, raw []byte, commit func(string, string) error) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	tmp, err := os.CreateTemp(dir.Name(), ".hb-config-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(raw); err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err = commit(tmp.Name(), path); err != nil {
		return err
	}
	return dir.Sync()
}
