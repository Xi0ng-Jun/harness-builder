package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"harness-builder/internal/examserver"
	"harness-builder/internal/experiment"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
	"harness-builder/internal/site"
)

// Known markers placed only in the owner's holdout tasks, answers and
// private grading data. They must never reach the development side.
const (
	rigTicketCanary = "RIG_TICKET_CANARY_7d41c2"
	rigAnswerCanary = "RIG_ANSWER_CANARY_9a03ee"
	rigGraderCanary = "RIG_GRADER_CANARY_51f6b8"
)

var rigCanaries = []string{rigTicketCanary, rigAnswerCanary, rigGraderCanary}

// rigModel is the offline model upstream shared by both domains. It records
// every request body so model inputs can be checked for holdout markers.
type rigModel struct {
	srv        *httptest.Server
	calls      atomic.Int32
	delayFirst atomic.Int64 // nanoseconds to delay the next holdout request
	editText   atomic.Value
	mu         sync.Mutex
	bodies     []string
}

func newRigModel(t *testing.T) *rigModel {
	m := &rigModel{}
	m.editText.Store("Improved")
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		m.calls.Add(1)
		m.mu.Lock()
		m.bodies = append(m.bodies, string(raw))
		m.mu.Unlock()
		var body struct {
			System string `json:"system"`
		}
		_ = json.Unmarshal(raw, &body)
		if d := m.delayFirst.Load(); d > 0 && strings.Contains(string(raw), rigTicketCanary) && m.delayFirst.CompareAndSwap(d, 0) {
			time.Sleep(time.Duration(d))
		}
		text := "{}"
		if strings.Contains(body.System, "This is the portable file editor.") {
			text = `{"files":{"prompt.txt":"` + m.editText.Load().(string) + `"},"reason":"dev"}`
		}
		_ = json.NewEncoder(w).Encode(plan.Object{"model": "offline", "content": []plan.Object{{"type": "text", "text": text}},
			"usage": plan.Object{"input_tokens": 5, "output_tokens": 3}})
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *rigModel) snapshot() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.bodies...)
}

// examRig is an owner project, exam store, restartable unix-socket exam
// server and a framing proxy that can cut the stream after N slot results.
type examRig struct {
	t                           *testing.T
	model                       *rigModel
	ownerRoot, devDir, storeDir string
	serverSock, proxySock       string
	store                       *examserver.Store
	meta                        examserver.PackMeta
	grant                       examserver.Grant
	stopSrv                     func()
	cutAfter                    atomic.Int32 // events forwarded before the cut; 0 = never
	drainServer                 atomic.Bool  // keep reading the server after the cut
	wireMu                      sync.Mutex
	wire                        bytes.Buffer
}

func newExamRig(t *testing.T, withoutModel bool, grantUses int) *examRig {
	t.Helper()
	r := &examRig{t: t, model: newRigModel(t)}
	ownerPlan := staticFixture(t)
	r.ownerRoot = ownerPlan.Project.Root
	t.Setenv("ANTHROPIC_BASE_URL", r.model.srv.URL)
	t.Setenv("HB_EXAM_SAME_USER_TEST", "")
	if withoutModel {
		appendFile(t, filepath.Join(r.ownerRoot, "project.toml"), "\n[exam]\nwithout_model = true\nuses = 2\n")
	}
	writeFile(t, filepath.Join(r.ownerRoot, "tickets/holdout/H01.txt"), "Secret ticket "+rigTicketCanary+"\n")
	writeFile(t, filepath.Join(r.ownerRoot, "answers/holdout/H01.json"), `{"queue":"`+rigAnswerCanary+`","priority":"P1"}`)
	writeFile(t, filepath.Join(r.ownerRoot, "answers/holdout/H02.json"), `{"queue":"`+rigGraderCanary+`","priority":"P2"}`)
	ownerPlan, err := resolveOwnerPlan(r.ownerRoot, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ownerPlan.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	r.storeDir = filepath.Join(t.TempDir(), "store")
	t.Cleanup(func() { writableTree(r.storeDir) })
	if r.store, err = examserver.Init(r.storeDir); err != nil {
		t.Fatal(err)
	}
	if r.meta, err = r.store.AddPack(t.Context(), ownerPlan, "test"); err != nil {
		t.Fatal(err)
	}
	g, token, err := r.store.CreateGrant(examserver.GrantOptions{Pack: r.meta.ID, Uses: grantUses, AllowedUIDs: []int{os.Geteuid()}})
	if err != nil {
		t.Fatal(err)
	}
	r.grant = g
	sockDir, err := os.MkdirTemp("/tmp", "hbr-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	r.serverSock, r.proxySock = filepath.Join(sockDir, "s.sock"), filepath.Join(sockDir, "p.sock")
	r.startServer()
	t.Cleanup(func() { r.stopSrv() })
	r.startProxy(sockDir)
	tokFile := filepath.Join(t.TempDir(), "tok")
	writeFile(t, tokFile, token+"\n")
	ownerProj, _, err := staticProject(r.ownerRoot, "")
	if err != nil {
		t.Fatal(err)
	}
	r.devDir = filepath.Join(t.TempDir(), "dev")
	t.Cleanup(func() { writableTree(r.devDir) })
	if err := r.store.ExportPublic(ownerProj, examserver.ExportOptions{PackID: r.meta.ID, OutDir: r.devDir, Backend: "unix:" + r.proxySock, GrantID: g.ID, TokenFile: tokFile}); err != nil {
		t.Fatal(err)
	}
	t.Chdir(r.devDir)
	if _, err := site.Prepare(r.devDir, site.Options{Local: true, Apply: true, Model: "offline"}); err != nil {
		t.Fatal(err)
	}
	return r
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func appendFile(t *testing.T, path, text string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, string(raw)+text)
}

// startServer (re)starts the exam server on the same socket with a freshly
// opened store, as after a restart of the exam domain.
func (r *examRig) startServer() {
	r.t.Helper()
	store, err := examserver.Open(r.storeDir)
	if err != nil {
		r.t.Fatal(err)
	}
	os.Remove(r.serverSock)
	ctx, cancel := context.WithCancel(context.Background())
	srv := &examserver.Server{Store: store, Resolve: func(root string) (*plan.Plan, error) { return resolveOwnerPlan(root, "") }}
	done := make(chan error, 1)
	go func() { done <- srv.ServeUnix(ctx, r.serverSock) }()
	for range 100 {
		if _, err := os.Stat(r.serverSock); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.stopSrv = func() {
		cancel()
		<-done
		r.stopSrv = func() {}
	}
}

func (r *examRig) restartServer() {
	r.stopSrv()
	r.startServer()
}

// startProxy relays client connections to the server and records the raw
// bytes in both directions. When cutAfter is armed, the client connection is
// dropped right after that many event frames; with drainServer the server
// side keeps being read to its final reply, so the server completes while
// the client misses the rest.
func (r *examRig) startProxy(dir string) {
	ln, err := net.Listen("unix", r.proxySock)
	if err != nil {
		r.t.Fatal(err)
	}
	var wg sync.WaitGroup
	r.t.Cleanup(func() { ln.Close(); wg.Wait() })
	record := func(b []byte) {
		r.wireMu.Lock()
		r.wire.Write(b)
		r.wireMu.Unlock()
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer c.Close()
				up, err := net.Dial("unix", r.serverSock)
				if err != nil {
					return
				}
				defer up.Close()
				go func() {
					buf := make([]byte, 32<<10)
					for {
						n, err := c.Read(buf)
						if n > 0 {
							record(buf[:n])
							if _, werr := up.Write(buf[:n]); werr != nil {
								return
							}
						}
						if err != nil {
							up.(*net.UnixConn).CloseWrite()
							return
						}
					}
				}()
				events, cut := int32(0), false
				for {
					var hdr [4]byte
					if _, err := io.ReadFull(up, hdr[:]); err != nil {
						return
					}
					payload := make([]byte, binary.BigEndian.Uint32(hdr[:]))
					if _, err := io.ReadFull(up, payload); err != nil {
						return
					}
					record(hdr[:])
					record(payload)
					var m struct {
						Type string `json:"type"`
					}
					_ = json.Unmarshal(payload, &m)
					if cut {
						if m.Type != "event" {
							return
						}
						continue
					}
					if _, err := c.Write(append(hdr[:], payload...)); err != nil {
						return
					}
					if m.Type == "event" {
						events++
						if n := r.cutAfter.Load(); n > 0 && events >= n {
							r.cutAfter.Store(0)
							c.Close()
							if !r.drainServer.Load() {
								return
							}
							cut = true
						}
					}
				}
			}()
		}
	}()
}

func (r *examRig) wireBytes() []byte {
	r.wireMu.Lock()
	defer r.wireMu.Unlock()
	return bytes.Clone(r.wire.Bytes())
}

// develop resolves the development plan and optimizes one experiment to a
// passed delivery.
func (r *examRig) develop() *plan.Plan {
	r.t.Helper()
	p, err := resolveStatic("")
	if err != nil {
		r.t.Fatal(err)
	}
	if err := p.Configure("90s", "1m"); err != nil {
		r.t.Fatal(err)
	}
	if _, err := p.Qualify(r.t.Context(), "", nil); err != nil {
		r.t.Fatal(err)
	}
	s, err := experiment.Open(r.t.Context(), p, p.ID, "test", nil)
	if err != nil {
		r.t.Fatal(err)
	}
	rt, err := s.Start(r.t.Context())
	if err != nil {
		s.Close()
		r.t.Fatal(err)
	}
	out, err := rt.Optimize()
	rt.Stop()
	s.Close()
	if err != nil || out["reached"] != true {
		r.t.Fatalf("optimize failed: %v %v", out, err)
	}
	return p
}

// runExam opens experiment id for its exam and runs (or closes) it.
func (r *examRig) runExam(p *plan.Plan, id string, closeOnly bool) (plan.Object, string, error) {
	r.t.Helper()
	es, err := experiment.OpenForExam(p, id)
	if err != nil {
		r.t.Fatal(err)
	}
	defer es.Close()
	final, err := es.RunExam(r.t.Context(), nil, closeOnly)
	return final, es.State, err
}

// ledgerKinds returns every record of the given kinds in state's ledger.
func ledgerKinds(t *testing.T, state string, kinds ...string) []plan.Object {
	t.Helper()
	var out []plan.Object
	_, err := ledger.Read(filepath.Join(state, "ledger"), func(rec ledger.Record) error {
		for _, k := range kinds {
			if rec.Kind == k {
				var d plan.Object
				if err := json.Unmarshal(rec.Data, &d); err != nil {
					return err
				}
				d["_kind"] = rec.Kind
				out = append(out, d)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
