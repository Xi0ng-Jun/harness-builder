package ledger

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

var pair = []Entry{{"run_finished", json.RawMessage(`{"run":"r0001"}`)}, {"baseline_run", json.RawMessage(`{"repeat":1,"run":"r0001"}`)}}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func get(t *testing.T, dir, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	must(t, err)
	return b
}
func put(t *testing.T, dir, name string, b []byte) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(dir, name), b, 0600))
}

func interrupted(t *testing.T, dir string) ([]byte, []byte, Head) {
	t.Helper()
	prefix, err := Append(dir, []Entry{{"experiment_started", json.RawMessage(`{"experiment":{"id":"000001"}}`)}})
	must(t, err)
	before, err := Read(dir, nil)
	must(t, err)
	lines, after, err := encode(before, pair)
	must(t, err)
	must(t, transaction{int64(len(prefix)), after}.prepare(dir, lines))
	return prefix, lines, after
}

func TestRecovery(t *testing.T) {
	for _, phase := range []string{"prepared", "partial", "first", "written", "committed"} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			prefix, lines, after := interrupted(t, dir)
			n := 0
			switch phase {
			case "partial":
				n = 13
			case "first":
				n = bytes.IndexByte(lines, '\n') + 1
			case "written", "committed":
				n = len(lines)
			}
			put(t, dir, logName, append(prefix, lines[:n]...))
			if phase == "committed" {
				put(t, dir, headName, after.bytes())
			}
			if h, err := Read(dir, nil); err != nil || h != after {
				t.Fatal(h, err)
			}
			if _, err := Append(dir, pair); !errors.Is(err, ErrPending) {
				t.Fatal(err)
			}
			preview, err := Pending(dir, "", nil)
			must(t, err)
			if preview != after || !bytes.Equal(get(t, dir, logName), append(prefix, lines[:n]...)) {
				t.Fatal("preview changed disk")
			}
			if _, err = Pending(dir, "unreviewed", nil); err == nil {
				t.Fatal("applied changed batch")
			}
			_, err = Pending(dir, preview.Hash, nil)
			must(t, err)
			got, err := Read(dir, nil)
			must(t, err)
			if got != after || !bytes.Equal(get(t, dir, logName), append(prefix, lines...)) {
				t.Fatal("not exactly once")
			}
			if _, err = Pending(dir, preview.Hash, nil); err == nil {
				t.Fatal("replayed committed batch")
			}
		})
	}
}

func TestRejectCorruption(t *testing.T) {
	for _, damage := range []string{"prefix", "suffix", "journal", "head", "ahead", "longer"} {
		t.Run(damage, func(t *testing.T) {
			dir := t.TempDir()
			prefix, lines, after := interrupted(t, dir)
			switch damage {
			case "prefix":
				prefix[10] ^= 1
				put(t, dir, logName, prefix)
			case "suffix":
				put(t, dir, logName, append(prefix, 'x'))
			case "journal":
				b := get(t, dir, journal)
				put(t, dir, journal, b[:bytes.LastIndexByte(b[:len(b)-1], '\n')+1])
			case "head":
				put(t, dir, headName, Head{7, after.Hash}.bytes())
			case "ahead":
				put(t, dir, headName, after.bytes())
			case "longer":
				put(t, dir, logName, append(append(prefix, lines...), 'x'))
			}
			before := map[string][]byte{}
			for _, name := range []string{logName, journal, headName} {
				before[name] = get(t, dir, name)
			}
			for _, key := range []string{"", after.Hash} {
				if _, err := Pending(dir, key, nil); err == nil {
					t.Fatal("accepted corruption")
				}
			}
			for name, b := range before {
				if !bytes.Equal(get(t, dir, name), b) {
					t.Fatal("changed ", name)
				}
			}
		})
	}
}

func TestFirstWrite(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "lock", nil)
	put(t, dir, logName, nil)
	lines, h, err := encode(Head{}, pair)
	must(t, err)
	must(t, transaction{0, h}.prepare(dir, lines))
	_, err = Pending(dir, h.Hash, nil)
	must(t, err)
	got, err := Read(dir, nil)
	must(t, err)
	if got != h {
		t.Fatal(got)
	}
}

func TestConcurrentBatches(t *testing.T) {
	dir := t.TempDir()
	data := `{"z":"` + strings.Repeat("工单\u2028", 40000) + `","a":0.0000001}`
	lines, err := Append(dir, []Entry{{"large", json.RawMessage(data)}})
	must(t, err)
	if !bytes.HasPrefix(lines, []byte(`{"data":{"a":1e-07,"z":"`)) {
		t.Fatal("not canonical")
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := Append(dir, pair); err != nil {
				t.Error(err)
			}
			if _, err := Read(dir, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	head, err := Read(dir, func(r Record) error {
		if r.Seq > 0 && r.Kind != pair[(r.Seq-1)%2].Kind {
			t.Fatal("interleaved batch")
		}
		return nil
	})
	must(t, err)
	if head.Count != 33 {
		t.Fatal(head)
	}
}

func TestInvalidAppend(t *testing.T) {
	dir := t.TempDir()
	original, err := Append(dir, pair)
	must(t, err)
	for _, invalid := range []string{`{"a":1,"a":2}`, `[]`, `{"n":1e999}`} {
		if _, err = Append(dir, []Entry{pair[0], {"bad", json.RawMessage(invalid)}}); err == nil {
			t.Fatal("accepted", invalid)
		}
		if !bytes.Equal(get(t, dir, logName), original) {
			t.Fatal("partial batch")
		}
	}
	put(t, dir, logName, original[:len(original)-1])
	if _, err = Append(dir, pair); err == nil {
		t.Fatal("appended after torn record")
	}
}

func TestDecodeFastEdgeCases(t *testing.T) {
	dir := t.TempDir()
	// Escaped/non-ASCII kind falls back to decode() cleanly, large >256KiB line exercises ErrBufferFull.
	big := `{"blob":"` + strings.Repeat("x", 300*1024) + `"}`
	lines, err := Append(dir, []Entry{
		{"plain", json.RawMessage(`{"a":1}`)},
		{"kind\"中文", json.RawMessage(`{"b":2}`)},
		{"huge", json.RawMessage(big)},
	})
	must(t, err)
	var seen []string
	h, err := Read(dir, func(r Record) error {
		seen = append(seen, r.Kind)
		return nil
	})
	must(t, err)
	if h.Count != 3 || seen[0] != "plain" || seen[1] != `kind"中文` || seen[2] != "huge" {
		t.Fatalf("unexpected records: head=%v seen=%v", h, seen)
	}
	// Tampered hash, tampered data, and leading-zero seq must all fail verification.
	first := bytes.Split(lines, []byte("\n"))[0]
	for _, bad := range [][]byte{
		bytes.Replace(first, []byte(`{"a":1}`), []byte(`{"a":2}`), 1),
		bytes.Replace(first, []byte(`"seq":0`), []byte(`"seq":00`), 1),
		bytes.Replace(first, []byte(`"plain"`), []byte(`"other"`), 1),
	} {
		if _, err := scan(bytes.NewReader(append(bad, '\n')), Head{}, nil); err == nil {
			t.Fatalf("expected failure for tampered line %q", bad)
		}
	}
}
