// Package ledger shares the immutable JSONL record format and lock with ledger.py.
package ledger

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"harness-builder/internal/identity"
)

const journal = "pending.jsonl"
const logName = "ledger.jsonl"
const headName = "head.json"

var ErrMissing = errors.New("no experiment ledger")
var ErrPending = errors.New("interrupted ledger write: resume the approved experiment before continuing")

type Event struct {
	Seq  int    `json:"seq"`
	Time string `json:"time"`
	Kind string `json:"kind"`
}
type Record struct {
	Event
	Data json.RawMessage `json:"data"`
	Hash string          `json:"hash"`
	Prev string          `json:"prev"`
}

type Head struct {
	Count int    `json:"count"`
	Hash  string `json:"hash"`
}

func (h Head) bytes() []byte { return fmt.Appendf(nil, `{"count":%d,"hash":%q}`, h.Count, h.Hash) }

func open(dir, name string, flags int) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || flags != os.O_RDONLY && info.Sys().(*syscall.Stat_t).Nlink != 1 {
		f.Close()
		return nil, fmt.Errorf("expected a regular ledger file: %s", name)
	}
	return f, nil
}

func lock(dir string, write bool) (*os.File, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("expected a real ledger directory")
	}
	flags, mode := os.O_RDONLY, syscall.LOCK_SH
	if write {
		flags, mode = os.O_RDWR|os.O_CREATE, syscall.LOCK_EX
	}
	f, err := open(dir, "lock", flags)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), mode); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func readHead(dir string) (Head, error) {
	var h Head
	f, err := open(dir, headName, os.O_RDONLY)
	if err != nil {
		return h, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 1025))
	if err != nil {
		return h, err
	}
	if json.Unmarshal(raw, &h) != nil || h.Count < 1 || len(h.Hash) != 64 || !bytes.Equal(raw, h.bytes()) {
		return Head{}, errors.New("invalid ledger head")
	}
	return h, nil
}

func tail(e Event, prev string) []byte {
	kind, _ := identity.Canonical(e.Kind)
	stamp, _ := identity.Canonical(e.Time)
	return fmt.Appendf(nil, `,"kind":%s,"prev":%q,"seq":%d,"time":%s}`, kind, prev, e.Seq, stamp)
}

// Hash the original data bytes, including float notation, without re-encoding
// model traces. The outer hash is the only field absent from the hashed body.
func decode(line []byte, h Head) (Record, error) {
	var r Record
	invalid := fmt.Errorf("ledger entry %d failed verification", h.Count)
	if json.Unmarshal(line, &r) != nil || r.Seq != h.Count || r.Prev != h.Hash || len(r.Hash) != 64 || len(r.Data) == 0 || r.Data[0] != '{' || r.Kind == "" || r.Time == "" {
		return r, invalid
	}
	prefix := []byte(`{"data":`)
	start := len(prefix) + len(r.Data)
	rest := tail(r.Event, h.Hash)
	field := `,"hash":"` + r.Hash + `"`
	if len(line) != start+len(field)+len(rest) || !bytes.HasPrefix(line, prefix) || !bytes.Equal(line[len(prefix):start], r.Data) || string(line[start:start+len(field)]) != field || !bytes.HasSuffix(line, rest) {
		return r, invalid
	}
	digest := sha256.New()
	digest.Write(line[:start])
	digest.Write(rest)
	if hex.EncodeToString(digest.Sum(nil)) != r.Hash {
		return r, invalid
	}
	return r, nil
}

var (
	linePrefix = []byte(`{"data":`)
	hashPrefix = []byte(`,"hash":"`)
	kindPrefix = []byte(`","kind":"`)
	prevPrefix = []byte(`","prev":"`)
	seqPrefix  = []byte(`","seq":`)
	timePrefix = []byte(`,"time":"`)
	timeSuffix = []byte(`"}`)
)

func isLowerHex64(b []byte) bool {
	if len(b) != 64 {
		return false
	}
	for _, c := range b {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isSafeASCII(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if c < 0x20 || c >= 0x7f || c == '"' || c == '\\' {
			return false
		}
	}
	return true
}

// decodeFast validates canonical ledger lines without reflection-based
// json.Unmarshal while preserving full json.Valid(data) and SHA-256 chain
// verification. Returns ok=false to fall back to decode() for escaped/non-ASCII
// metadata strings or unexpected layouts.
func decodeFast(line []byte, h Head, digest hash.Hash, sumBuf []byte, hexBuf []byte) (Record, bool, error) {
	var r Record
	if !bytes.HasPrefix(line, linePrefix) || !bytes.HasSuffix(line, timeSuffix) {
		return r, false, nil
	}
	// Parse outer suffix fields from the right (metadata strings never contain
	// quotes or backslashes on the fast path).
	pos := len(line) - len(timeSuffix)
	iTime := bytes.LastIndex(line[:pos], timePrefix)
	if iTime < 0 {
		return r, false, nil
	}
	timeBytes := line[iTime+len(timePrefix) : pos]
	if !isSafeASCII(timeBytes) {
		return r, false, nil
	}
	iSeq := bytes.LastIndex(line[:iTime], seqPrefix)
	if iSeq < 0 {
		return r, false, nil
	}
	seqBytes := line[iSeq+len(seqPrefix) : iTime]
	if len(seqBytes) == 0 || (len(seqBytes) > 1 && seqBytes[0] == '0') {
		return r, false, nil
	}
	seq, err := strconv.Atoi(string(seqBytes))
	if err != nil || seq != h.Count {
		return r, true, fmt.Errorf("ledger entry %d failed verification", h.Count)
	}
	iPrev := bytes.LastIndex(line[:iSeq], prevPrefix)
	if iPrev < 0 {
		return r, false, nil
	}
	prevBytes := line[iPrev+len(prevPrefix) : iSeq]
	if len(prevBytes) != len(h.Hash) || string(prevBytes) != h.Hash {
		return r, true, fmt.Errorf("ledger entry %d failed verification", h.Count)
	}
	iKind := bytes.LastIndex(line[:iPrev], kindPrefix)
	if iKind < 0 {
		return r, false, nil
	}
	kindBytes := line[iKind+len(kindPrefix) : iPrev]
	if !isSafeASCII(kindBytes) {
		return r, false, nil
	}
	iHash := iKind - 64 - len(hashPrefix)
	if iHash < len(linePrefix)+2 || !bytes.Equal(line[iHash:iHash+len(hashPrefix)], hashPrefix) {
		return r, false, nil
	}
	hashBytes := line[iHash+len(hashPrefix) : iKind]
	if !isLowerHex64(hashBytes) {
		return r, false, nil
	}
	data := line[len(linePrefix):iHash]
	if len(data) < 2 || data[0] != '{' || !json.Valid(data) {
		return r, false, nil
	}
	digest.Reset()
	digest.Write(line[:iHash])
	digest.Write(line[iKind+1:]) // `,"kind":"..."...,"time":"..."}`
	hex.Encode(hexBuf, digest.Sum(sumBuf[:0]))
	if !bytes.Equal(hexBuf, hashBytes) {
		return r, true, fmt.Errorf("ledger entry %d failed verification", h.Count)
	}
	r = Record{
		Event: Event{Seq: seq, Time: string(timeBytes), Kind: string(kindBytes)},
		Data:  bytes.Clone(data),
		Hash:  string(hashBytes),
		Prev:  h.Hash,
	}
	return r, true, nil
}

func scan(input io.Reader, h Head, visit func(Record) error) (Head, error) {
	stream := bufio.NewReaderSize(input, 256*1024)
	digest := sha256.New()
	var sumBuf [sha256.Size]byte
	var hexBuf [sha256.Size * 2]byte
	var lineBuf []byte
	for {
		frag, err := stream.ReadSlice('\n')
		var line []byte
		if err == bufio.ErrBufferFull {
			lineBuf = append(lineBuf[:0], frag...)
			for err == bufio.ErrBufferFull {
				frag, err = stream.ReadSlice('\n')
				lineBuf = append(lineBuf, frag...)
			}
			line = lineBuf
		} else {
			line = frag
		}
		if err == io.EOF && len(line) == 0 {
			return h, nil
		}
		if err != nil {
			return h, fmt.Errorf("incomplete ledger: %w", err)
		}
		body := line[:len(line)-1]
		r, handled, derr := decodeFast(body, h, digest, sumBuf[:0], hexBuf[:])
		if !handled {
			r, derr = decode(body, h)
		}
		if derr != nil {
			return h, derr
		}
		if visit != nil {
			if err = visit(r); err != nil {
				return h, err
			}
		}
		h = Head{r.Seq + 1, r.Hash}
	}
}

func clean(dir string) error {
	_, err := os.Lstat(filepath.Join(dir, journal))
	if err == nil {
		return ErrPending
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Capture committed length and head under the same lock. Callers must not
// expose results collected by visit until the whole chain verifies.
func Read(dir string, visit func(Record) error) (Head, error) {
	f, err := open(dir, logName, os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		if err = clean(dir); err != nil {
			return Head{}, err
		}
		if _, err = os.Lstat(filepath.Join(dir, headName)); errors.Is(err, os.ErrNotExist) {
			return Head{}, ErrMissing
		}
		return Head{}, errors.New("missing ledger file")
	}
	if err != nil {
		return Head{}, err
	}
	defer f.Close()
	guard, err := lock(dir, false)
	if err != nil {
		return Head{}, err
	}
	if err = clean(dir); err != nil {
		guard.Close()
		if errors.Is(err, ErrPending) {
			return Pending(dir, "", visit)
		}
		return Head{}, err
	}
	info, err := f.Stat()
	if err != nil {
		guard.Close()
		return Head{}, err
	}
	head, err := readHead(dir)
	guard.Close()
	if err != nil {
		return Head{}, err
	}
	actual, err := scan(io.LimitReader(f, info.Size()), Head{}, visit)
	if err != nil {
		return Head{}, err
	}
	if head != actual {
		return Head{}, errors.New("mismatched ledger head")
	}
	return actual, nil
}
