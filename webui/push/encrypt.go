// SPDX-License-Identifier: AGPL-3.0-or-later

package push

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
)

// recordSize is the aes128gcm record size written into the body header. It only
// needs to exceed payload + delimiter + tag; 4096 is the conventional value.
const recordSize = 4096

// encrypt seals payload for the subscription per RFC 8291 (Web Push message
// encryption) using the aes128gcm content coding of RFC 8188. It returns the
// complete request body: an 86-octet header (salt || rs || idlen || ephemeral
// public key) followed by the AES-128-GCM ciphertext of payload || 0x02.
//
// The key schedule matches the reference implementation (http_ece):
//
//	ikm    = ECDH(as_private, ua_public)
//	secret = HKDF(salt=auth_secret, ikm, "WebPush: info" || 0x00 || ua_public || as_public, 32)
//	prk    = HKDF-Extract(salt=random16, secret)
//	cek    = HKDF-Expand(prk, "Content-Encoding: aes128gcm" || 0x00, 16)
//	nonce  = HKDF-Expand(prk, "Content-Encoding: nonce" || 0x00, 12)
func encrypt(uaPublic, authSecret, payload []byte) ([]byte, error) {
	if len(authSecret) != 16 {
		return nil, fmt.Errorf("subscription auth must be 16 bytes, got %d", len(authSecret))
	}

	asPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("ephemeral key: %w", err)
	}
	asPublic := asPriv.PublicKey().Bytes()

	uaKey, err := ecdh.P256().NewPublicKey(uaPublic)
	if err != nil {
		return nil, fmt.Errorf("subscription p256dh: %w", err)
	}
	shared, err := asPriv.ECDH(uaKey)
	if err != nil {
		return nil, fmt.Errorf("ecdh: %w", err)
	}

	// key_info = "WebPush: info" || 0x00 || ua_public || as_public.
	keyInfo := make([]byte, 0, len("WebPush: info")+1+len(uaPublic)+len(asPublic))
	keyInfo = append(keyInfo, "WebPush: info\x00"...)
	keyInfo = append(keyInfo, uaPublic...)
	keyInfo = append(keyInfo, asPublic...)
	secret, err := hkdf.Key(sha256.New, shared, authSecret, string(keyInfo), 32)
	if err != nil {
		return nil, err
	}

	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("salt: %w", err)
	}
	prk, err := hkdf.Extract(sha256.New, secret, salt)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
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
	// Per RFC 8188 §2, each aes128gcm record carries up to rs - 16 (GCM tag)
	// - 1 (padding delimiter) plaintext bytes. Non-final records carry 0x01;
	// the final record carries 0x02. Splitting keeps arbitrarily sized
	// payloads valid instead of overflowing a single 4096-byte record.
	maxPlainChunk := recordSize - gcm.Overhead() - 1
	body := make([]byte, 0, 16+4+1+len(asPublic)+len(payload)+gcm.Overhead()+1)
	body = append(body, salt...)
	body = append(body, byte(recordSize>>24), byte(recordSize>>16), byte(recordSize>>8), byte(recordSize&0xff))
	body = append(body, byte(len(asPublic)))
	body = append(body, asPublic...)
	seq := uint64(0)
	baseNonce := make([]byte, len(nonce))
	copy(baseNonce, nonce)
	for offset := 0; ; offset += maxPlainChunk {
		end := offset + maxPlainChunk
		final := end >= len(payload)
		if final {
			end = len(payload)
		}
		pt := make([]byte, 0, (end-offset)+1)
		pt = append(pt, payload[offset:end]...)
		if final {
			pt = append(pt, 0x02)
		} else {
			pt = append(pt, 0x01)
		}
		recNonce := make([]byte, len(baseNonce))
		copy(recNonce, baseNonce)
		for i := 0; i < 8; i++ {
			recNonce[len(recNonce)-1-i] ^= byte(seq >> (8 * i))
		}
		ct := gcm.Seal(nil, recNonce, pt, nil)
		body = append(body, ct...)
		seq++
		if final {
			break
		}
	}
	return body, nil
}
