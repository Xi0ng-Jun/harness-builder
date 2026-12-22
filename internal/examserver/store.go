// Package examserver implements the independent exam domain server, store,
// pack registration, public project export, grants and protocol handler.
package examserver

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"harness-builder/internal/examproto"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
)

const EngineVersion = "native-exam-1"

// Store owns the exam domain's private data: signing key, monotonic ledger,
// frozen packs, uploaded candidate objects, grants and exam sitting metadata.
type Store struct {
	Dir         string
	Key         ed25519.PrivateKey
	Pub         ed25519.PublicKey
	Fingerprint string
	mu          sync.Mutex
}

var subdirs = []string{"packs", "objects", "uploads", "grants", "exams", "server-ledger"}

// Init creates a new mode-0700 exam store with a fresh ed25519 signing key.
func Init(dir string) (*Store, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(abs); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("exam store directory already exists")
	}
	if err := os.Mkdir(abs, 0o700); err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(abs)
		}
	}()
	for _, sub := range subdirs {
		if err := os.Mkdir(filepath.Join(abs, sub), 0o700); err != nil {
			return nil, err
		}
	}
	key, err := examproto.GenerateKey()
	if err != nil {
		return nil, err
	}
	if err := examproto.SaveKey(filepath.Join(abs, "signing.key"), key); err != nil {
		return nil, err
	}
	pub := key.Public().(ed25519.PublicKey)
	s := &Store{Dir: abs, Key: key, Pub: pub, Fingerprint: examproto.Fingerprint(pub)}
	if _, err := s.SignRecord("store_initialized", map[string]any{"engine": EngineVersion}); err != nil {
		return nil, err
	}
	ok = true
	return s, nil
}

// Open validates ownership and strict 0700 permissions on an existing store.
func Open(dir string) (*Store, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil || real != abs {
		return nil, errors.New("exam store unavailable or symlinked")
	}
	info, err := os.Lstat(real)
	if err != nil || !info.IsDir() {
		return nil, errors.New("exam store must be a directory")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("exam store must not be group or world accessible (chmod 0700)")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() {
		return nil, errors.New("exam store must be owned by the server account")
	}
	for _, sub := range subdirs {
		if si, err := os.Lstat(filepath.Join(real, sub)); err != nil || !si.IsDir() {
			return nil, fmt.Errorf("exam store missing %s", sub)
		}
	}
	key, err := examproto.LoadKey(filepath.Join(real, "signing.key"))
	if err != nil {
		return nil, err
	}
	pub := key.Public().(ed25519.PublicKey)
	return &Store{Dir: real, Key: key, Pub: pub, Fingerprint: examproto.Fingerprint(pub)}, nil
}

// SignRecord appends kind+fields to server-ledger to allocate a monotonic
// server_seq and returns the signed record.
func (s *Store) SignRecord(kind string, fields map[string]any) (examproto.SignedRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := map[string]any{"kind": kind, "fingerprint": s.Fingerprint}
	for k, v := range fields {
		rec[k] = v
	}
	raw, err := identity.Canonical(rec)
	if err != nil {
		return examproto.SignedRecord{}, err
	}
	logDir := filepath.Join(s.Dir, "server-ledger")
	if _, err := ledger.Append(logDir, []ledger.Entry{{Kind: kind, Data: raw}}); err != nil {
		return examproto.SignedRecord{}, err
	}
	head, err := ledger.Read(logDir, nil)
	if err != nil {
		return examproto.SignedRecord{}, err
	}
	rec["server_seq"] = json.Number(fmt.Sprintf("%d", head.Count))
	return examproto.Sign(s.Key, rec)
}

func (s *Store) objectDir(hash string) string { return filepath.Join(s.Dir, "objects", hash) }
func (s *Store) packDir(hash string) string   { return filepath.Join(s.Dir, "packs", hash) }
func (s *Store) grantPath(id string) string   { return filepath.Join(s.Dir, "grants", id+".json") }
func (s *Store) examPath(ref string) string   { return filepath.Join(s.Dir, "exams", ref+".json") }

// HasObject reports whether the content-addressed object tree exists.
func (s *Store) HasObject(hash string) bool {
	info, err := os.Lstat(s.objectDir(hash))
	return err == nil && info.IsDir()
}

func writeJSONAtomic(path string, v any) error {
	encoded, err := json.Marshal(v)
	if err != nil {
		return err
	}
	decoded, err := identity.Decode(encoded)
	if err != nil {
		return err
	}
	raw, err := identity.Canonical(decoded)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(raw, '\n'))
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func readJSONFile(path string, v any) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("expected a regular metadata file")
	}
	dec := json.NewDecoder(f)
	dec.UseNumber()
	return dec.Decode(v)
}

func (s *Store) withLock(name string, fn func() error) error {
	f, err := os.OpenFile(filepath.Join(s.Dir, name+".lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}
