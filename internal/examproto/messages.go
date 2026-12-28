package examproto

import (
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
)

// Message types.
const (
	TypeHello    = "hello"
	TypeAuth     = "auth"
	TypeDescribe = "describe"
	TypePutBegin = "put_begin"
	TypePutChunk = "put_chunk"
	TypePutEnd   = "put_end"
	TypeStart    = "start"
	TypeSit      = "sit"
	TypeClose    = "close"
	TypeStatus   = "status"

	TypeOK    = "ok"
	TypeError = "error"
	TypeEvent = "event"
)

// Error codes carried in error bodies.
const (
	CodeAuthFailed      = "AUTH_FAILED"
	CodeUsesExhausted   = "USES_EXHAUSTED"
	CodeObjectMismatch  = "OBJECT_MISMATCH"
	CodeExamChanged     = "EXAM_CHANGED"
	CodeExamOpen        = "EXAM_OPEN"
	CodeNotFound        = "NOT_FOUND"
	CodeApprovalPending = "APPROVAL_PENDING"
	CodeProtocol        = "PROTOCOL"
	CodeInternal        = "INTERNAL"
)

// Benchmark exam protocol identifier negotiated explicitly over Hello and Start.
const ExamProtocolBenchmarkV1 = "benchmark-paired-v1"

// MaxChunk bounds put_chunk data so the base64 body stays far below MaxFrame.
const MaxChunk = 4 << 20

func isRequest(typ string) bool {
	switch typ {
	case TypeHello, TypeAuth, TypeDescribe, TypePutBegin, TypePutChunk, TypePutEnd,
		TypeStart, TypeSit, TypeClose, TypeStatus:
		return true
	}
	return false
}

func knownType(typ string) bool {
	return isRequest(typ) || typ == TypeOK || typ == TypeError || typ == TypeEvent
}

// Error is the body of an error response and implements error.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	if e.Message == "" {
		return "exam server: " + e.Code
	}
	return "exam server: " + e.Code + ": " + e.Message
}

// Errorf builds an error response. Never put secrets in the message.
func Errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

var (
	codePattern  = regexp.MustCompile(`^[A-Z][A-Z_]{0,63}$`)
	namePattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	hashPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	errBadFields = protoErr("invalid request fields")
)

func (e Error) validate() error {
	if !codePattern.MatchString(e.Code) || len(e.Message) > 4096 {
		return protoErr("invalid error body")
	}
	return nil
}

// Request bodies.
type (
	HelloRequest struct {
		ClientNonce  string `json:"client_nonce"`
		ExamProtocol string `json:"exam_protocol,omitempty"`
	}
	AuthRequest struct {
		Grant string `json:"grant"`
		MAC   string `json:"mac"`
	}
	DescribeRequest struct{}
	PutBeginRequest struct {
		Hash string `json:"hash"`
		Size int64  `json:"size"`
	}
	PutChunkRequest struct {
		Hash   string `json:"hash"`
		Offset int64  `json:"offset"`
		Data   []byte `json:"data"`
	}
	PutEndRequest struct {
		Hash string `json:"hash"`
	}
	// StartRequest carries the idempotency key, the resolved plan and the
	// exam_started fields as decoded JSON (json.Number numbers).
	StartRequest struct {
		Request string         `json:"request"`
		Plan    map[string]any `json:"plan"`
		Start   map[string]any `json:"start"`
	}
	SitRequest struct {
		ExamRef string `json:"exam_ref"`
		Since   int64  `json:"since"`
	}
	CloseRequest struct {
		ExamRef string `json:"exam_ref"`
		// Since is the first slot index the client has not mirrored; the
		// server replays recorded slots from there before exam_closed.
		Since int64 `json:"since,omitempty"`
	}
	StatusRequest struct {
		ExamRef string `json:"exam_ref"`
	}
)

// Response bodies. sit, close and event bodies are SignedRecord.
type (
	// Domain is the server's view of the isolation between the peers.
	Domain struct {
		Kind    string `json:"kind"`
		UID     int    `json:"uid"`
		Machine string `json:"machine"`
	}
	HelloOK struct {
		ServerKey    string `json:"server_key"`
		Fingerprint  string `json:"fingerprint"`
		Engine       string `json:"engine"`
		ExamProtocol string `json:"exam_protocol,omitempty"`
		Domain       Domain `json:"domain"`
		ServerNonce  string `json:"server_nonce"`
		Sig          string `json:"sig"`
	}
	AuthOK struct {
		Grant           string `json:"grant"`
		Pack            string `json:"pack"`
		UsesLeft        int    `json:"uses_left"`
		RequireApproval bool   `json:"require_approval"`
	}
	DescribeOK struct {
		Descriptor SignedRecord `json:"descriptor"`
	}
	PutOK struct {
		Present bool `json:"present"`
	}
	StartOK struct {
		ExamRef string `json:"exam_ref"`
		SignedRecord
	}
	StatusOK struct {
		Progress map[string]any `json:"progress"`
	}
)

func (r HelloRequest) validate() error {
	if _, err := decodeNonce(r.ClientNonce); err != nil {
		return err
	}
	if r.ExamProtocol != "" && !namePattern.MatchString(r.ExamProtocol) {
		return errBadFields
	}
	return nil
}

func (r AuthRequest) validate() error {
	if !namePattern.MatchString(r.Grant) || !hashPattern.MatchString(r.MAC) {
		return errBadFields
	}
	return nil
}

func (r PutBeginRequest) validate() error {
	if !hashPattern.MatchString(r.Hash) || r.Size < 0 {
		return errBadFields
	}
	return nil
}

func (r PutChunkRequest) validate() error {
	if !hashPattern.MatchString(r.Hash) || r.Offset < 0 || len(r.Data) > MaxChunk {
		return errBadFields
	}
	return nil
}

func (r PutEndRequest) validate() error {
	if !hashPattern.MatchString(r.Hash) {
		return errBadFields
	}
	return nil
}

func (r StartRequest) validate() error {
	if !namePattern.MatchString(r.Request) || r.Plan == nil || r.Start == nil {
		return errBadFields
	}
	return nil
}

func (r SitRequest) validate() error {
	if !namePattern.MatchString(r.ExamRef) || r.Since < 0 {
		return errBadFields
	}
	return nil
}

func (r CloseRequest) validate() error {
	if r.Since < 0 {
		return errBadFields
	}
	return validRef(r.ExamRef)
}
func (r StatusRequest) validate() error { return validRef(r.ExamRef) }

func validRef(ref string) error {
	if !namePattern.MatchString(ref) {
		return errBadFields
	}
	return nil
}

// DecodeRequest strictly decodes and validates a request body. It returns
// the body by value, e.g. HelloRequest for a hello message.
func DecodeRequest(m Message) (any, error) {
	var v interface{ validate() error }
	var err error
	switch m.Type {
	case TypeHello:
		v, err = decodeAs[HelloRequest](m)
	case TypeAuth:
		v, err = decodeAs[AuthRequest](m)
	case TypeDescribe:
		var d DescribeRequest
		return d, m.Decode(&d)
	case TypePutBegin:
		v, err = decodeAs[PutBeginRequest](m)
	case TypePutChunk:
		v, err = decodeAs[PutChunkRequest](m)
	case TypePutEnd:
		v, err = decodeAs[PutEndRequest](m)
	case TypeStart:
		v, err = decodeAs[StartRequest](m)
	case TypeSit:
		v, err = decodeAs[SitRequest](m)
	case TypeClose:
		v, err = decodeAs[CloseRequest](m)
	case TypeStatus:
		v, err = decodeAs[StatusRequest](m)
	default:
		return nil, protoErr("not a request")
	}
	if err != nil {
		return nil, err
	}
	if err := v.validate(); err != nil {
		return nil, err
	}
	return v, nil
}

func decodeAs[T interface{ validate() error }](m Message) (T, error) {
	var v T
	err := m.Decode(&v)
	return v, err
}

// decodeError decodes an error body, tolerating nothing malformed.
func decodeError(m Message) (*Error, error) {
	var e Error
	if err := m.Decode(&e); err != nil {
		return nil, err
	}
	if err := e.validate(); err != nil {
		return nil, err
	}
	return &e, nil
}

var errNonce = errors.New("nonce must be 32 random bytes in base64")

func decodeNonce(s string) ([]byte, error) {
	b, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || len(b) != NonceSize {
		return nil, errNonce
	}
	return b, nil
}
