package qualification

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"

	"harness-builder/internal/identity"
)

// The transitional controller supplies the staging and process callbacks.
// End of input is cancellation, never permission to publish evidence.
type adapter struct {
	input  *bufio.Reader
	output *json.Encoder
}

func (a adapter) call(op string, message object) error {
	message["op"] = op
	if err := a.output.Encode(message); err != nil {
		return err
	}
	line, err := a.input.ReadString('\n')
	if err != nil {
		return err
	}
	if line != op+"\n" {
		return errors.New("qualification operation not confirmed")
	}
	return nil
}

func (a adapter) Prepare(_ context.Context, dest string) error {
	return a.call("prepare", object{"directory": dest})
}
func (a adapter) Execute(_ context.Context, _ string, index int, id string) error {
	return a.call("execute", object{"index": index, "id": id})
}
func (a adapter) Recheck(_ context.Context) error { return a.call("recheck", object{}) }

func RunControl(in io.Reader, out io.Writer) error {
	a := adapter{bufio.NewReader(in), json.NewEncoder(out)}
	raw, err := a.input.ReadBytes('\n')
	if err != nil {
		return err
	}
	var s Session
	if err = decode(raw, &s); err != nil {
		return err
	}
	row, err := s.Run(context.Background(), a)
	if errors.Is(err, ErrBusy) {
		return a.output.Encode(object{"op": "busy"})
	}
	if err != nil {
		return err
	}
	return a.output.Encode(object{"op": "done", "sample": row})
}

func decode(raw []byte, s *Session) error {
	value, err := identity.Decode(raw)
	if err != nil {
		return err
	}
	data, _ := value.(object)
	binding, _ := data["binding"].(object)
	if err = json.Unmarshal(raw, s); err != nil {
		return err
	}
	s.Binding = binding
	return nil
}
