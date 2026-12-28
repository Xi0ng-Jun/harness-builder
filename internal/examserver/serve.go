package examserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/examproto"
	"harness-builder/internal/identity"
	"harness-builder/internal/plan"
)

// ExamRecord persists the mapping from a client start request to its sitting.
type ExamRecord struct {
	ExamRef     string            `json:"exam_ref"`
	RequestID   string            `json:"request_id"`
	GrantID     string            `json:"grant_id"`
	PackID      string            `json:"pack_id"`
	SittingName string            `json:"sitting_name"`
	ExamID      string            `json:"exam_id"`
	StartAlias  map[string]any    `json:"start_alias"`
	ObjectDirs  map[string]string `json:"object_dirs"`
	Plan        map[string]any    `json:"plan"`
	Started     bool              `json:"started"`
	Finished    bool              `json:"finished"`
	Closed      bool              `json:"closed"`
}

// PlanResolver resolves the owner project plan for a stored pack.
type PlanResolver func(projectRoot string) (*plan.Plan, error)

// Server serves examproto connections against a Store.
type Server struct {
	Store   *Store
	Resolve PlanResolver
	mu      sync.Mutex
}

// ServeUnix accepts unix socket connections until ctx is canceled.
func (srv *Server) ServeUnix(ctx context.Context, path string) error {
	ln, err := examproto.Listen(path)
	if err != nil {
		return err
	}
	defer ln.Close()
	if err := os.Chmod(path, 0o660); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	var wg sync.WaitGroup
	for {
		conn, peer, err := ln.Accept()
		if err != nil {
			wg.Wait()
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		self := examproto.LocalIdentity()
		kind := examproto.Classify(self, examproto.Identity{UID: peer.UID, Machine: self.Machine})
		domain := examproto.Domain{Kind: kind, UID: self.UID, Machine: self.Machine}
		h := &session{srv: srv, domain: domain, peerUID: peer.UID, hasPeer: true, uploads: map[string]*upload{}}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = examproto.Serve(ctx, conn, h, 0)
		}()
	}
}

// ServeStdio serves a single ssh forced-command session over stdin/stdout.
func (srv *Server) ServeStdio(ctx context.Context) error {
	conn, err := examproto.Stdio()
	if err != nil {
		return err
	}
	self := examproto.LocalIdentity()
	// Over stdio the client classifies remoteness using its own identity.
	domain := examproto.Domain{Kind: examproto.DomainSameUserTest, UID: self.UID, Machine: self.Machine}
	h := &session{srv: srv, domain: domain, uploads: map[string]*upload{}}
	return examproto.Serve(ctx, conn, h, 0)
}

type upload struct {
	size int64
	buf  []byte
}

type session struct {
	srv          *Server
	domain       examproto.Domain
	peerUID      int
	hasPeer      bool
	examProtocol string
	clientNonce  string
	serverNonce  string
	helloDone    bool
	grant        Grant
	meta         PackMeta
	authed       bool
	uploads      map[string]*upload
}

func (h *session) Handle(ctx context.Context, req examproto.Request, emit func(examproto.SignedRecord) error) (any, error) {
	switch req.Type {
	case examproto.TypeHello:
		r := req.Body.(examproto.HelloRequest)
		if r.ExamProtocol != "" && r.ExamProtocol != examproto.ExamProtocolBenchmarkV1 {
			return nil, examproto.Errorf(examproto.CodeProtocol, "unsupported exam_protocol %q", r.ExamProtocol)
		}
		sn, err := examproto.NewNonce()
		if err != nil {
			return nil, err
		}
		h.clientNonce, h.serverNonce, h.examProtocol, h.helloDone = r.ClientNonce, sn, r.ExamProtocol, true
		ok := examproto.HelloOK{
			Engine:       EngineVersion,
			ExamProtocol: r.ExamProtocol,
			Domain:       h.domain,
			ServerNonce:  sn,
		}
		if err := examproto.SignHello(h.srv.Store.Key, &ok, r.ClientNonce); err != nil {
			return nil, err
		}
		return ok, nil
	case examproto.TypeAuth:
		if !h.helloDone {
			return nil, examproto.Errorf(examproto.CodeProtocol, "hello required before auth")
		}
		r := req.Body.(examproto.AuthRequest)
		g, err := h.srv.Store.LoadGrant(r.Grant)
		if err != nil || !examproto.VerifyMAC(g.TokenHash, h.clientNonce, h.serverNonce, r.MAC) {
			return nil, examproto.Errorf(examproto.CodeAuthFailed, "invalid grant or credentials")
		}
		if h.hasPeer && !g.AllowsUID(h.peerUID) {
			return nil, examproto.Errorf(examproto.CodeAuthFailed, "peer uid not permitted for this grant")
		}
		meta, err := h.srv.Store.LoadPack(g.Pack)
		if err != nil {
			return nil, examproto.Errorf(examproto.CodeInternal, "pack unavailable")
		}
		if meta.Mode == benchmark.ProjectMode && h.examProtocol != examproto.ExamProtocolBenchmarkV1 {
			return nil, examproto.Errorf(examproto.CodeProtocol, "benchmark pack requires exam_protocol %q", examproto.ExamProtocolBenchmarkV1)
		}
		if meta.Mode == "" && h.examProtocol != "" {
			return nil, examproto.Errorf(examproto.CodeProtocol, "pack does not support exam_protocol %q", h.examProtocol)
		}
		h.grant, h.meta, h.authed = g, meta, true
		return examproto.AuthOK{
			Grant:           g.ID,
			Pack:            g.Pack,
			UsesLeft:        max(0, g.Uses-len(g.UsedSittings)),
			RequireApproval: g.RequireApproval,
		}, nil
	}
	if !h.authed {
		return nil, examproto.Errorf(examproto.CodeAuthFailed, "authentication required")
	}
	switch req.Type {
	case examproto.TypeDescribe:
		return examproto.DescribeOK{Descriptor: h.meta.Descriptor}, nil
	case examproto.TypePutBegin:
		return h.putBegin(req.Body.(examproto.PutBeginRequest))
	case examproto.TypePutChunk:
		return h.putChunk(req.Body.(examproto.PutChunkRequest))
	case examproto.TypePutEnd:
		return h.putEnd(req.Body.(examproto.PutEndRequest))
	case examproto.TypeStart:
		return h.startExam(req.Body.(examproto.StartRequest))
	case examproto.TypeSit:
		return h.sitExam(ctx, req.Body.(examproto.SitRequest), emit)
	case examproto.TypeClose:
		return h.closeExam(ctx, req.Body.(examproto.CloseRequest), emit)
	case examproto.TypeStatus:
		return h.statusExam(req.Body.(examproto.StatusRequest))
	}
	return nil, examproto.Errorf(examproto.CodeProtocol, "unsupported request")
}

func (h *session) putBegin(r examproto.PutBeginRequest) (any, error) {
	if r.Size > MaxArchiveBytes {
		return nil, examproto.Errorf(examproto.CodeObjectMismatch, "object exceeds max size")
	}
	if h.srv.Store.HasObject(r.Hash) {
		return examproto.PutOK{Present: true}, nil
	}
	h.uploads[r.Hash] = &upload{size: r.Size, buf: make([]byte, 0, min(r.Size, 1<<20))}
	return examproto.PutOK{Present: false}, nil
}

func (h *session) putChunk(r examproto.PutChunkRequest) (any, error) {
	u := h.uploads[r.Hash]
	if u == nil {
		if h.srv.Store.HasObject(r.Hash) {
			return examproto.PutOK{Present: true}, nil
		}
		return nil, examproto.Errorf(examproto.CodeProtocol, "put_begin required")
	}
	if r.Offset != int64(len(u.buf)) || r.Offset+int64(len(r.Data)) > u.size {
		return nil, examproto.Errorf(examproto.CodeObjectMismatch, "invalid chunk offset or length")
	}
	u.buf = append(u.buf, r.Data...)
	return examproto.PutOK{Present: false}, nil
}

func (h *session) putEnd(r examproto.PutEndRequest) (any, error) {
	if h.srv.Store.HasObject(r.Hash) {
		delete(h.uploads, r.Hash)
		return examproto.PutOK{Present: true}, nil
	}
	u := h.uploads[r.Hash]
	delete(h.uploads, r.Hash)
	if u == nil || int64(len(u.buf)) != u.size {
		return nil, examproto.Errorf(examproto.CodeObjectMismatch, "incomplete object upload")
	}
	dest := h.srv.Store.objectDir(r.Hash)
	if err := UnpackTree(u.buf, dest, r.Hash); err != nil {
		if !h.srv.Store.HasObject(r.Hash) {
			return nil, examproto.Errorf(examproto.CodeObjectMismatch, "%s", err.Error())
		}
	}
	return examproto.PutOK{Present: true}, nil
}

func (h *session) startExam(r examproto.StartRequest) (any, error) {
	var out examproto.StartOK
	err := h.srv.Store.withLock("state", func() error {
		g, err := h.srv.Store.LoadGrant(h.grant.ID)
		if err != nil {
			return examproto.Errorf(examproto.CodeAuthFailed, "grant unavailable")
		}
		// Idempotent replay for the exact same request id.
		for _, ref := range g.UsedSittings {
			var rec ExamRecord
			if err := readJSONFile(h.srv.Store.examPath(ref), &rec); err != nil {
				continue
			}
			if rec.RequestID == r.Request {
				if !sameCanon(rec.StartAlias, r.Start) {
					return examproto.Errorf(examproto.CodeExamChanged, "request id reused with different start")
				}
				sr, err := h.srv.Store.SignRecord("exam_started", map[string]any{
					"exam_ref": rec.ExamRef,
					"request":  rec.RequestID,
					"start":    rec.StartAlias,
				})
				if err != nil {
					return err
				}
				out = examproto.StartOK{ExamRef: rec.ExamRef, SignedRecord: sr}
				return nil
			}
			if !rec.Finished && !rec.Closed {
				return examproto.Errorf(examproto.CodeExamOpen, "another exam sitting is open on this grant")
			}
		}
		// Check the whole request against the approved frozen pack before
		// any approval or use is consumed.
		purpose, err := validateStartForPack(h.meta, h.examProtocol, r)
		if err != nil {
			return err
		}
		for _, ref := range g.UsedSittings {
			var rec ExamRecord
			if err := readJSONFile(h.srv.Store.examPath(ref), &rec); err != nil {
				return examproto.Errorf(examproto.CodeInternal, "grant history unreadable")
			}
			prev, _ := rec.Plan["purpose"].(string)
			if prev != purpose {
				return examproto.Errorf(examproto.CodeExamChanged, "grant already used for a %s; a %s needs its own grant", prev, purpose)
			}
			// Development is closed once an exam starts: a later sitting on
			// the same grant must examine the same delivered version.
			if purpose == PurposeExam && deliveredHash(rec.StartAlias) != deliveredHash(r.Start) {
				return examproto.Errorf(examproto.CodeExamChanged, "delivered version differs from the earlier exam on this grant; development after an exam is not allowed")
			}
		}
		if g.RequireApproval && !slices.Contains(g.ApprovedRequests, r.Request) {
			return examproto.Errorf(examproto.CodeApprovalPending, "owner approval required for request %s", r.Request)
		}
		if len(g.UsedSittings) >= allowedUses(g, h.meta) {
			return examproto.Errorf(examproto.CodeUsesExhausted, "grant uses exhausted")
		}
		// The owner project must still match the sealed pack.
		if h.srv.Resolve != nil {
			ownerPlan, err := h.srv.Resolve(h.meta.ProjectRoot)
			if err != nil {
				return examproto.Errorf(examproto.CodeExamChanged, "owner project no longer resolves; the sealed pack cannot be examined")
			}
			if _, err := h.srv.Store.openPackHandle(h.meta, ownerPlan); err != nil {
				return examproto.Errorf(examproto.CodeExamChanged, "owner project changed after the pack was sealed")
			}
		}
		// Ensure all objects are already uploaded and match content hashes.
		rawObjs, _ := r.Start["objects"].([]any)
		objDirs := map[string]string{}
		for _, item := range rawObjs {
			obj, _ := item.(map[string]any)
			name, _ := obj["name"].(string)
			hash, _ := obj["hash"].(string)
			if name == "" || len(hash) != 64 || !h.srv.Store.HasObject(hash) {
				return examproto.Errorf(examproto.CodeObjectMismatch, "object %s missing in exam store", name)
			}
			objDirs[name] = h.srv.Store.objectDir(hash)
		}
		var rb [6]byte
		if _, err := rand.Read(rb[:]); err != nil {
			return err
		}
		examRef := "ex" + hex.EncodeToString(rb[:])
		sitNum := h.srv.Store.nextSittingNum(h.meta.ID)
		examID, _ := r.Start["exam"].(string)
		if examID == "" {
			examID = fmt.Sprintf("x%04d", len(g.UsedSittings)+1)
		}
		rec := ExamRecord{
			ExamRef:     examRef,
			RequestID:   r.Request,
			GrantID:     g.ID,
			PackID:      h.meta.ID,
			SittingName: fmt.Sprintf("s%06d", sitNum),
			ExamID:      examID,
			StartAlias:  r.Start,
			ObjectDirs:  objDirs,
			Plan:        r.Plan,
			Started:     true,
		}
		if err := writeJSONAtomic(h.srv.Store.examPath(examRef), rec); err != nil {
			return err
		}
		g.UsedSittings = append(g.UsedSittings, examRef)
		if err := h.srv.Store.SaveGrant(g); err != nil {
			return err
		}
		sr, err := h.srv.Store.SignRecord("exam_started", map[string]any{
			"exam_ref": examRef,
			"request":  r.Request,
			"start":    r.Start,
		})
		if err != nil {
			return err
		}
		out = examproto.StartOK{ExamRef: examRef, SignedRecord: sr}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// normalizeJSONNumbers treats exact integer representations such as 60 and 60.0
// as equal (identity.Canonical writes whole float64s with ".0" while
// encoding/json omits it), without rounding fractional or >2^52 values.
func normalizeJSONNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		s := string(x)
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return i
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) &&
			math.Trunc(f) == f && f >= -(1<<52) && f <= (1<<52) {
			return int64(f)
		}
		return x
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && math.Trunc(x) == x && x >= -(1<<52) && x <= (1<<52) {
			return int64(x)
		}
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = normalizeJSONNumbers(item)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = normalizeJSONNumbers(item)
		}
		return out
	default:
		return v
	}
}

func sameCanon(a, b any) bool {
	x, err1 := identity.Canonical(normalizeJSONNumbers(a))
	y, err2 := identity.Canonical(normalizeJSONNumbers(b))
	return err1 == nil && err2 == nil && string(x) == string(y)
}

func (h *session) loadExam(ref string) (ExamRecord, error) {
	var rec ExamRecord
	if strings.ContainsAny(ref, "/\\.") || ref == "" {
		return rec, examproto.Errorf(examproto.CodeNotFound, "exam not found")
	}
	if err := readJSONFile(h.srv.Store.examPath(ref), &rec); err != nil {
		return rec, examproto.Errorf(examproto.CodeNotFound, "exam not found")
	}
	if rec.GrantID != h.grant.ID {
		return rec, examproto.Errorf(examproto.CodeNotFound, "exam not found")
	}
	return rec, nil
}

// nextSittingNum picks an unused sNNNNNN directory name across all grants for
// packID so concurrent or sequential grants never share a sitting directory.
func (s *Store) nextSittingNum(packID string) int {
	entries, err := os.ReadDir(filepath.Join(s.Dir, "exams"))
	if err != nil {
		return 1
	}
	best := 0
	for _, ent := range entries {
		var rec ExamRecord
		if readJSONFile(filepath.Join(s.Dir, "exams", ent.Name()), &rec) != nil || rec.PackID != packID {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(rec.SittingName, "s%d", &n); err == nil && n > best {
			best = n
		}
	}
	return best + 1
}
