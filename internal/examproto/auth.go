package examproto

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"regexp"
)

// NonceSize is the length of hello nonces before base64 encoding.
const NonceSize = 32

// tokenPrefix marks grant tokens. A token is longer than SHA-256's 64-byte
// HMAC block, so HMAC keys it with sha256(token): the server can verify
// HMAC-SHA256(token, ...) while storing only HashToken(token).
const tokenPrefix = "hbx1_"

var tokenPattern = regexp.MustCompile(`^hbx1_[A-Za-z0-9_-]{86}$`)

var errToken = errors.New("malformed exam grant token")

// NewNonce returns 32 random bytes in standard base64.
func NewNonce() (string, error) {
	b := make([]byte, NonceSize)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// NewToken returns a fresh grant token (shown once, stored hashed).
func NewToken() (string, error) {
	b := make([]byte, 64)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return tokenPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// ValidToken reports whether token has the NewToken format.
func ValidToken(token string) bool { return tokenPattern.MatchString(token) }

// HashToken is the lowercase hex SHA-256 stored by the server.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func macInput(clientNonce, serverNonce string) ([]byte, error) {
	c, err := decodeNonce(clientNonce)
	if err != nil {
		return nil, err
	}
	s, err := decodeNonce(serverNonce)
	if err != nil {
		return nil, err
	}
	return append(c, s...), nil
}

// ClientMAC computes hex HMAC-SHA256(token, client_nonce || server_nonce)
// over the raw nonce bytes.
func ClientMAC(token, clientNonce, serverNonce string) (string, error) {
	if !ValidToken(token) {
		return "", errToken
	}
	msg, err := macInput(clientNonce, serverNonce)
	if err != nil {
		return "", err
	}
	h := hmac.New(sha256.New, []byte(token))
	h.Write(msg)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// VerifyMAC checks a client MAC against the stored token hash in constant
// time. It is equivalent to recomputing ClientMAC with the token itself.
func VerifyMAC(tokenHash, clientNonce, serverNonce, mac string) bool {
	key, err := hex.DecodeString(tokenHash)
	if err != nil || len(key) != sha256.Size {
		return false
	}
	got, err := hex.DecodeString(mac)
	if err != nil || len(got) != sha256.Size {
		return false
	}
	msg, err := macInput(clientNonce, serverNonce)
	if err != nil {
		return false
	}
	h := hmac.New(sha256.New, key)
	h.Write(msg)
	return hmac.Equal(h.Sum(nil), got)
}
