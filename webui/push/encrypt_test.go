// SPDX-License-Identifier: AGPL-3.0-or-later

package push

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"testing"
)

func TestEncryptRoundTrip(t *testing.T) {
	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	uaPublic := uaPriv.PublicKey().Bytes()
	authSecret := make([]byte, 16)
	if _, err := rand.Read(authSecret); err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"title":"hi","body":"needs review","id":"abc"}`)

	body, err := encrypt(uaPublic, authSecret, payload)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decryptForTest(body, uaPriv, uaPublic, authSecret)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("round trip = %q, want %q", got, payload)
	}
}

func TestEncryptBodyHeader(t *testing.T) {
	uaPriv, _ := ecdh.P256().GenerateKey(rand.Reader)
	uaPublic := uaPriv.PublicKey().Bytes()
	authSecret := make([]byte, 16)

	body, err := encrypt(uaPublic, authSecret, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	if len(body) < 21 {
		t.Fatalf("body too short: %d bytes", len(body))
	}
	rs := binary.BigEndian.Uint32(body[16:20])
	if rs != recordSize {
		t.Fatalf("rs = %d, want %d", rs, recordSize)
	}
	idlen := body[20]
	if idlen != 65 {
		t.Fatalf("idlen = %d, want 65", idlen)
	}
	// header (21 + 65) + ciphertext(1 payload + 1 delimiter) + 16 tag.
	if want := 21 + 65 + 1 + 1 + 16; len(body) != want {
		t.Fatalf("body length = %d, want %d", len(body), want)
	}
}

func TestEncryptRejectsBadAuth(t *testing.T) {
	if _, err := encrypt(make([]byte, 65), make([]byte, 8), []byte("x")); err == nil {
		t.Fatal("expected error for 8-byte auth secret")
	}
}

func TestEncryptMultiRecordRoundTrip(t *testing.T) {
	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	uaPublic := uaPriv.PublicKey().Bytes()
	authSecret := make([]byte, 16)
	if _, err := rand.Read(authSecret); err != nil {
		t.Fatal(err)
	}
	maxPlain := recordSize - 16 - 1
	for _, size := range []int{0, maxPlain, maxPlain + 1, 10000} {
		payload := make([]byte, size)
		if _, err := rand.Read(payload); err != nil {
			t.Fatal(err)
		}
		body, err := encrypt(uaPublic, authSecret, payload)
		if err != nil {
			t.Fatalf("size %d encrypt: %v", size, err)
		}
		got, err := decryptForTest(body, uaPriv, uaPublic, authSecret)
		if err != nil {
			t.Fatalf("size %d decrypt: %v", size, err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("size %d round trip mismatch (got %d bytes, want %d)", size, len(got), len(payload))
		}
	}
}

// decryptForTest is an independent reference decryption written directly from
// RFC 8291/8188 (including multi-record splitting), deliberately not sharing
// the encrypt path under test.
func decryptForTest(body []byte, uaPriv *ecdh.PrivateKey, uaPublic, authSecret []byte) ([]byte, error) {
	if len(body) < 21 {
		return nil, errors.New("body too short")
	}
	salt := body[:16]
	rs := int(binary.BigEndian.Uint32(body[16:20]))
	if rs < 18 {
		return nil, errors.New("invalid record size")
	}
	idlen := int(body[20])
	if len(body) < 21+idlen {
		return nil, errors.New("truncated header")
	}
	asPublic := body[21 : 21+idlen]
	ct := body[21+idlen:]

	asKey, err := ecdh.P256().NewPublicKey(asPublic)
	if err != nil {
		return nil, err
	}
	shared, err := uaPriv.ECDH(asKey)
	if err != nil {
		return nil, err
	}

	keyInfo := append(append([]byte("WebPush: info\x00"), uaPublic...), asPublic...)
	secret, err := hkdf.Key(sha256.New, shared, authSecret, string(keyInfo), 32)
	if err != nil {
		return nil, err
	}
	prk, err := hkdf.Extract(sha256.New, secret, salt)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	baseNonce, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	var out []byte
	for seq := uint64(0); ; seq++ {
		if len(ct) == 0 {
			return nil, errors.New("missing final record")
		}
		chunkLen := rs
		if len(ct) < chunkLen {
			chunkLen = len(ct)
		}
		chunk := ct[:chunkLen]
		ct = ct[chunkLen:]
		recNonce := append([]byte(nil), baseNonce...)
		for i := range 8 {
			recNonce[len(recNonce)-1-i] ^= byte(seq >> (8 * i))
		}
		pt, err := gcm.Open(nil, recNonce, chunk, nil)
		if err != nil {
			return nil, err
		}
		if len(pt) == 0 {
			return nil, errors.New("empty plaintext record")
		}
		delim := pt[len(pt)-1]
		switch delim {
		case 0x01:
			if len(ct) == 0 {
				return nil, errors.New("non-final delimiter on last record")
			}
			out = append(out, pt[:len(pt)-1]...)
		case 0x02:
			if len(ct) != 0 {
				return nil, errors.New("trailing data after final record")
			}
			out = append(out, pt[:len(pt)-1]...)
			return out, nil
		default:
			return nil, errors.New("invalid padding delimiter")
		}
	}
}
