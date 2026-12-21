package examproto

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestSignVerify(t *testing.T) {
	key := testKey(t)
	pub := key.Public().(ed25519.PublicKey)
	in := map[string]any{"kind": "slot_result", "server_seq": 3, "score": 2.0, "tags": []string{"a"}}
	sr, err := Sign(key, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, touched := in["fingerprint"]; touched {
		t.Fatal("Sign modified its input")
	}
	if sr.Record["score"] != json.Number("2.0") || sr.Record["fingerprint"] != Fingerprint(pub) {
		t.Fatalf("record not normalized: %#v", sr.Record)
	}
	if err := VerifyRecord(pub, sr); err != nil {
		t.Fatal(err)
	}
	if seq, err := RecordSeq(sr.Record); err != nil || seq != 3 {
		t.Fatalf("seq %d %v", seq, err)
	}
	// The record survives the wire unchanged.
	raw, err := EncodeMessage(1, TypeEvent, sr)
	if err != nil {
		t.Fatal(err)
	}
	m, err := DecodeMessage(raw)
	if err != nil {
		t.Fatal(err)
	}
	var got SignedRecord
	if err := m.Decode(&got); err != nil {
		t.Fatal(err)
	}
	if err := VerifyRecord(pub, got); err != nil {
		t.Fatalf("after transport: %v", err)
	}

	tampered := SignedRecord{Record: map[string]any{}, Sig: sr.Sig}
	for k, v := range sr.Record {
		tampered.Record[k] = v
	}
	tampered.Record["score"] = json.Number("3.0")
	if VerifyRecord(pub, tampered) == nil {
		t.Fatal("tampered record verified")
	}
	other := testKey(t)
	if VerifyRecord(other.Public().(ed25519.PublicKey), sr) == nil {
		t.Fatal("verified with another key")
	}
	if VerifyRecord(pub, SignedRecord{Record: sr.Record, Sig: "!!"}) == nil {
		t.Fatal("garbage signature verified")
	}
	// A valid signature over a record naming another key is still refused.
	forged, err := Sign(other, map[string]any{"kind": "x"})
	if err != nil {
		t.Fatal(err)
	}
	forged.Record["fingerprint"] = Fingerprint(pub)
	if VerifyRecord(other.Public().(ed25519.PublicKey), forged) == nil {
		t.Fatal("fingerprint mismatch accepted")
	}
	if _, err := Sign(key, map[string]any{"kind": "x", "fingerprint": strings.Repeat("0", 64)}); err == nil {
		t.Fatal("signed a record for another fingerprint")
	}
	if _, err := Sign(key, map[string]any{"server_seq": 1}); err == nil {
		t.Fatal("signed a record without kind")
	}
}

func TestKeyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "server.key")
	key := testKey(t)
	if err := SaveKey(path, key); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}
	if err := SaveKey(path, key); err == nil {
		t.Fatal("overwrote an existing key")
	}
	loaded, err := LoadKey(path)
	if err != nil || !loaded.Equal(key) {
		t.Fatalf("load: %v", err)
	}
	link := filepath.Join(dir, "link.key")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKey(link); err == nil {
		t.Fatal("followed a symlinked key")
	}
	for _, mode := range []os.FileMode{0o640, 0o604, 0o660} {
		os.Chmod(path, mode)
		if _, err := LoadKey(path); err == nil {
			t.Fatalf("loaded key with mode %v", mode)
		}
	}
	os.Chmod(path, 0o600)
	junk := filepath.Join(dir, "junk.key")
	os.WriteFile(junk, []byte("not a key"), 0o600)
	if _, err := LoadKey(junk); err == nil {
		t.Fatal("loaded junk")
	}
	if _, err := LoadKey(dir); err == nil {
		t.Fatal("loaded a directory")
	}
}

func descriptor(t *testing.T, key ed25519.PrivateKey, edit func(map[string]any)) []byte {
	t.Helper()
	pub := key.Public().(ed25519.PublicKey)
	rec := map[string]any{
		"kind": "exam_descriptor", "protocol": 1, "server_key": EncodePublicKey(pub),
		"pack": strings.Repeat("b", 64), "tasks": []string{"E01", "E02"},
		"settings": map[string]any{"repeats": 1, "uses": 1},
	}
	if edit != nil {
		edit(rec)
	}
	sr, err := Sign(key, rec)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(sr)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestVerifyDescriptor(t *testing.T) {
	key := testKey(t)
	pinned := Fingerprint(key.Public().(ed25519.PublicKey))
	rec, err := VerifyDescriptor(descriptor(t, key, nil), pinned)
	if err != nil || rec["pack"] != strings.Repeat("b", 64) {
		t.Fatalf("%v %v", rec, err)
	}
	other := testKey(t)
	otherPin := Fingerprint(other.Public().(ed25519.PublicKey))
	if _, err := VerifyDescriptor(descriptor(t, key, nil), otherPin); err == nil {
		t.Fatal("accepted a descriptor from an unpinned key")
	}
	if _, err := VerifyDescriptor(descriptor(t, key, nil), strings.ToUpper(pinned)); err == nil {
		t.Fatal("accepted a malformed pin")
	}
	// Signed by another key but claiming the pinned server_key.
	swapped := descriptor(t, other, func(r map[string]any) { r["server_key"] = EncodePublicKey(key.Public().(ed25519.PublicKey)) })
	if _, err := VerifyDescriptor(swapped, pinned); err == nil {
		t.Fatal("accepted a descriptor signed by another key")
	}
	for name, edit := range map[string]func(map[string]any){
		"kind":     func(r map[string]any) { r["kind"] = "exam_started" },
		"protocol": func(r map[string]any) { r["protocol"] = 2 },
	} {
		if _, err := VerifyDescriptor(descriptor(t, key, edit), pinned); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	raw := descriptor(t, key, nil)
	tampered := strings.Replace(string(raw), "E02", "E03", 1)
	if _, err := VerifyDescriptor([]byte(tampered), pinned); err == nil {
		t.Fatal("accepted a tampered descriptor")
	}
	extra := strings.Replace(string(raw), `"sig"`, `"extra":1,"sig"`, 1)
	if _, err := VerifyDescriptor([]byte(extra), pinned); err == nil {
		t.Fatal("accepted unknown descriptor fields")
	}
}

func TestHelloSignature(t *testing.T) {
	key := testKey(t)
	pinned := Fingerprint(key.Public().(ed25519.PublicKey))
	cn, sn := mustNonce(t), mustNonce(t)
	ok := HelloOK{Engine: "hb-native 1", Domain: Domain{Kind: DomainSeparateUID, UID: 1001, Machine: "m"}, ServerNonce: sn}
	if err := SignHello(key, &ok, cn); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyHello(ok, cn, pinned); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyHello(ok, mustNonce(t), pinned); err == nil {
		t.Fatal("replayed hello verified for another client nonce")
	}
	changed := ok
	changed.Domain.Kind = DomainRemote
	if _, err := VerifyHello(changed, cn, pinned); err == nil {
		t.Fatal("tampered domain verified")
	}
	if _, err := VerifyHello(ok, cn, strings.Repeat("0", 64)); err == nil {
		t.Fatal("unpinned key verified")
	}
}

func TestMAC(t *testing.T) {
	token, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if !ValidToken(token) || len(token) <= sha256.BlockSize {
		t.Fatalf("token %d bytes", len(token))
	}
	cn, sn := mustNonce(t), mustNonce(t)
	mac, err := ClientMAC(token, cn, sn)
	if err != nil {
		t.Fatal(err)
	}
	// The MAC is literally HMAC-SHA256(token, client||server).
	c, _ := decodeNonce(cn)
	s, _ := decodeNonce(sn)
	h := hmac.New(sha256.New, []byte(token))
	h.Write(append(c, s...))
	if mac != hex.EncodeToString(h.Sum(nil)) {
		t.Fatal("MAC is not HMAC-SHA256(token, nonces)")
	}
	stored := HashToken(token)
	if !VerifyMAC(stored, cn, sn, mac) {
		t.Fatal("valid MAC refused")
	}
	other, _ := NewToken()
	for name, ok := range map[string]bool{
		"other token":   VerifyMAC(HashToken(other), cn, sn, mac),
		"swapped nonce": VerifyMAC(stored, sn, cn, mac),
		"fresh nonce":   VerifyMAC(stored, cn, mustNonce(t), mac),
		"short mac":     VerifyMAC(stored, cn, sn, mac[:62]),
		"bad hash":      VerifyMAC("zz", cn, sn, mac),
		"bad nonce":     VerifyMAC(stored, "AAAA", sn, mac),
	} {
		if ok {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := ClientMAC("short-token", cn, sn); err == nil {
		t.Fatal("accepted a short token")
	}
	if _, err := ClientMAC(token, cn, sn); err != nil || strings.Contains(err2s(err), token) {
		t.Fatal("unexpected")
	}
}

func err2s(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
