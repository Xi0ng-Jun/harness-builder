package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"time"
)

type operation struct {
	Op, Owner, Pool, Model, Role, Key, Path string
	Caps                                    Caps
	Rules                                   []Rule
	Seconds                                 *float64
	Deadline                                int64
}

func (g *Gateway) execute(op operation) (any, error) {
	wait := time.Duration(-1)
	if op.Seconds != nil {
		wait = time.Duration(max(0, *op.Seconds) * float64(time.Second))
	}
	switch op.Op {
	case "issue":
		return g.IssueWithRules(op.Owner, op.Pool, op.Model, op.Caps, op.Role, op.Rules)
	case "close":
		return g.CloseKey(op.Key, wait)
	case "idle":
		return g.WaitIdle(wait), nil
	case "usage":
		return g.PoolUsage(op.Pool), nil
	case "inflight":
		return g.Inflight(op.Pool), nil
	case "exceeded":
		return g.Exceeded(op.Pool), nil
	case "caps":
		g.SetCaps(op.Pool, op.Caps)
	case "deadline":
		var t time.Time
		if op.Deadline != 0 {
			t = time.Now().Add(time.Until(time.Unix(0, op.Deadline)))
		}
		g.SetDeadline(t)
	case "unix":
		return nil, g.StartUnix(op.Path)
	case "stop_unix":
		g.StopUnix()
	default:
		return nil, errors.New("unknown gateway operation")
	}
	return nil, nil
}

// Only the parent owns the control pipes. No control endpoints are exposed
// on the model listener. Losing the parent automatically closes the server.
func Control(in io.Reader, out io.Writer) error {
	read, write := json.NewDecoder(in), json.NewEncoder(out)
	respond := func(result any, err error) error {
		if err != nil {
			return write.Encode(object{"error": err.Error()})
		}
		return write.Encode(object{"result": result})
	}
	var cfg struct {
		Config
		Probe *Probe
	}
	if read.Decode(&cfg) != nil {
		return errors.New("invalid gateway configuration")
	}
	g, err := New(cfg.Config)
	if err != nil {
		return respond(nil, err)
	}
	defer g.Stop()
	if cfg.Probe != nil {
		return respond(g.Ask(*cfg.Probe))
	}
	addr, err := g.Start()
	if err != nil {
		return respond(nil, err)
	}
	if err = respond(addr, nil); err != nil {
		return err
	}
	for {
		var op operation
		if err = read.Decode(&op); err == io.EOF {
			return nil
		} else if err != nil {
			return errors.New("invalid gateway command")
		}
		if err = respond(g.execute(op)); err != nil {
			return err
		}
	}
}
