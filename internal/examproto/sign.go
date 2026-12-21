package examproto

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"strconv"
	"syscall"

	"harness-builder/internal/identity"
)

// SignedRecord is a server record and its ed25519 signature (base64) over
// identity.Canonical(Record). Record holds decoded JSON values.
type SignedRecord struct {
	Record map[string]any `json:"record"`
	Sig    string         `json:"sig"`
}

var errSignature = errors.New("exam server signature does not verify")

// GenerateKey creates a new server signing key.
func GenerateKey() (ed25519.PrivateKey, error) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	return key, err
}

// SaveKey writes key as a PKCS#8 PEM file with mode 0600. It never
// overwrites an existing file or follows a link.
func SaveKey(path string, key ed25519.PrivateKey) error {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return errors.New("cannot encode signing key")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	err = pem.Encode(f, &pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
		return fmt.Errorf("write signing key %s: %w", path, err)
	}
	return nil
}

// LoadKey reads a key written by SaveKey. It refuses links, non-regular
// files, files owned by another user and files with any group or other
// permission bits.
func LoadKey(path string) (ed25519.PrivateKey, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open signing key %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || int(st.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("signing key %s is not a regular file owned by this user", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("signing key %s is accessible to group or others; chmod 600 it", path)
	}
	raw, err := io.ReadAll(io.LimitReader(f, 16<<10))
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf("signing key %s is not a PEM private key", path)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, ok := parsed.(ed25519.PrivateKey)
	if err != nil || !ok {
		return nil, fmt.Errorf("signing key %s is not an ed25519 key", path)
	}
	return key, nil
}

// Fingerprint is the lowercase hex SHA-256 of the raw public key.
func Fingerprint(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:])
}

// EncodePublicKey returns the standard base64 of the raw public key.
func EncodePublicKey(pub ed25519.PublicKey) string { return base64.StdEncoding.EncodeToString(pub) }

// ParsePublicKey decodes EncodePublicKey output.
func ParsePublicKey(s string) (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("malformed exam server key")
	}
	return ed25519.PublicKey(b), nil
}

// Sign signs a record after normalizing it to decoded JSON values, so the
// returned Record encodes to exactly the signed bytes. It sets
// record.fingerprint to the key's fingerprint and refuses a different one.
// The input map is not modified.
func Sign(key ed25519.PrivateKey, record map[string]any) (SignedRecord, error) {
	fp := Fingerprint(key.Public().(ed25519.PublicKey))
	rec := maps.Clone(record)
	if rec == nil {
		rec = map[string]any{}
	}
	if old, ok := rec["fingerprint"]; ok && old != fp {
		return SignedRecord{}, errors.New("record fingerprint belongs to another key")
	}
	rec["fingerprint"] = fp
	if _, ok := rec["kind"].(string); !ok {
		return SignedRecord{}, errors.New("signed records need a kind")
	}
	raw, err := identity.Canonical(rec)
	if err != nil {
		return SignedRecord{}, err
	}
	v, err := identity.Decode(raw)
	if err != nil {
		return SignedRecord{}, err
	}
	sig := ed25519.Sign(key, raw)
	return SignedRecord{Record: v.(map[string]any), Sig: base64.StdEncoding.EncodeToString(sig)}, nil
}

// Verify checks sig over identity.Canonical(record).
func Verify(pub ed25519.PublicKey, record map[string]any, sig string) error {
	if len(pub) != ed25519.PublicKeySize || record == nil {
		return errSignature
	}
	s, err := base64.StdEncoding.Strict().DecodeString(sig)
	if err != nil || len(s) != ed25519.SignatureSize {
		return errSignature
	}
	raw, err := identity.Canonical(record)
	if err != nil || !ed25519.Verify(pub, raw, s) {
		return errSignature
	}
	return nil
}

// VerifyRecord checks the signature, that record.kind is a string and that
// record.fingerprint names pub.
func VerifyRecord(pub ed25519.PublicKey, sr SignedRecord) error {
	if err := Verify(pub, sr.Record, sr.Sig); err != nil {
		return err
	}
	if _, ok := sr.Record["kind"].(string); !ok {
		return errors.New("signed record has no kind")
	}
	if fp, _ := sr.Record["fingerprint"].(string); fp != Fingerprint(pub) {
		return errors.New("signed record names another server key")
	}
	return nil
}

// RecordSeq returns record.server_seq as a non-negative integer.
func RecordSeq(record map[string]any) (int64, error) {
	n, ok := intField(record["server_seq"])
	if !ok || n < 0 {
		return 0, errors.New("signed record has no valid server_seq")
	}
	return n, nil
}

func intField(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		n, err := strconv.ParseInt(string(x), 10, 64)
		return n, err == nil
	case int:
		return int64(x), true
	case int64:
		return x, true
	}
	return 0, false
}

// VerifyDescriptor parses exam-descriptor.json and verifies it against the
// pinned server fingerprint, returning the record.
func VerifyDescriptor(raw []byte, pinned string) (map[string]any, error) {
	var sr SignedRecord
	if err := decodeStrict(raw, &sr); err != nil {
		return nil, errors.New("malformed exam descriptor")
	}
	if err := VerifyDescriptorRecord(sr, pinned); err != nil {
		return nil, err
	}
	return sr.Record, nil
}

// VerifyDescriptorRecord verifies an already decoded descriptor.
func VerifyDescriptorRecord(sr SignedRecord, pinned string) error {
	if !hashPattern.MatchString(pinned) {
		return errors.New("pinned exam server key must be a 64-digit lowercase hex fingerprint")
	}
	rec := sr.Record
	if kind, _ := rec["kind"].(string); kind != "exam_descriptor" {
		return errors.New("not an exam descriptor")
	}
	if p, ok := intField(rec["protocol"]); !ok || p != Protocol {
		return errors.New("exam descriptor uses an unsupported protocol")
	}
	keyText, _ := rec["server_key"].(string)
	pub, err := ParsePublicKey(keyText)
	if err != nil {
		return err
	}
	if Fingerprint(pub) != pinned {
		return errors.New("exam descriptor is signed by a different server key than the pinned one")
	}
	return VerifyRecord(pub, sr)
}

func helloPayload(ok HelloOK, clientNonce string) ([]byte, error) {
	ok.Sig = ""
	raw, err := json.Marshal(ok)
	if err != nil {
		return nil, err
	}
	v, err := identity.Decode(raw)
	if err != nil {
		return nil, err
	}
	m := v.(map[string]any)
	delete(m, "sig")
	m["client_nonce"] = clientNonce
	return identity.Canonical(m)
}

// SignHello fills ServerKey, Fingerprint and Sig. The signature covers the
// response without sig plus the client's nonce.
func SignHello(key ed25519.PrivateKey, ok *HelloOK, clientNonce string) error {
	pub := key.Public().(ed25519.PublicKey)
	ok.ServerKey = EncodePublicKey(pub)
	ok.Fingerprint = Fingerprint(pub)
	raw, err := helloPayload(*ok, clientNonce)
	if err != nil {
		return err
	}
	ok.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(key, raw))
	return nil
}

// VerifyHello checks a hello response against the pinned fingerprint and
// the nonce this client sent, returning the server key.
func VerifyHello(ok HelloOK, clientNonce, pinned string) (ed25519.PublicKey, error) {
	pub, err := ParsePublicKey(ok.ServerKey)
	if err != nil {
		return nil, err
	}
	if fp := Fingerprint(pub); fp != pinned || ok.Fingerprint != fp {
		return nil, errors.New("exam server key does not match the pinned fingerprint")
	}
	if _, err := decodeNonce(ok.ServerNonce); err != nil {
		return nil, err
	}
	switch ok.Domain.Kind {
	case DomainSeparateUID, DomainRemote, DomainSameUserTest:
	default:
		return nil, errors.New("exam server reported an unknown domain kind")
	}
	raw, err := helloPayload(ok, clientNonce)
	if err != nil {
		return nil, err
	}
	s, err := base64.StdEncoding.Strict().DecodeString(ok.Sig)
	if err != nil || len(s) != ed25519.SignatureSize || !ed25519.Verify(pub, raw, s) {
		return nil, errSignature
	}
	return pub, nil
}
