package ledger

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
)

type request struct {
	Dir      string  `json:"dir"`
	Action   string  `json:"action"`
	Entries  []Entry `json:"entries"`
	Expected string  `json:"expected"`
}

func (q request) execute() (any, error) {
	if !filepath.IsAbs(q.Dir) {
		return nil, errors.New("expected absolute ledger path")
	}
	switch q.Action {
	case "append":
		lines, err := Append(q.Dir, q.Entries)
		if err != nil {
			return nil, err
		}
		records := make([]json.RawMessage, 0, len(q.Entries))
		for _, line := range bytes.Split(bytes.TrimSuffix(lines, []byte{'\n'}), []byte{'\n'}) {
			records = append(records, line)
		}
		return records, nil
	case "preview":
		var entries []Record
		head, err := Pending(q.Dir, "", func(r Record) error {
			entries = append(entries, r)
			return nil
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"entries": entries, "head": head}, nil
	case "recover":
		if q.Expected == "" {
			return nil, errors.New("missing reviewed head")
		}
		return Pending(q.Dir, q.Expected, nil)
	}
	return nil, errors.New("unknown ledger operation")
}

// One request at a time over private pipes. A broken connection never causes
// the client to replay a potentially committed write.
func Control(in io.Reader, out io.Writer) error {
	d := json.NewDecoder(in)
	d.DisallowUnknownFields()
	e := json.NewEncoder(out)
	for {
		var q request
		if err := d.Decode(&q); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		result, err := q.execute()
		if err != nil {
			result = map[string]string{"error": err.Error()}
		}
		if err = e.Encode(result); err != nil {
			return err
		}
	}
}
