// SPDX-License-Identifier: AGPL-3.0-or-later

package security

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
)

// sealAll is the round-trip helper: it seals plaintext and returns the archive.
func sealAll(t *testing.T, passphrase string, plaintext []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	s, err := NewSealer(&buf, passphrase)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	if _, err := s.Write(plaintext); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return buf.Bytes()
}

func openAll(t *testing.T, passphrase string, archive []byte) ([]byte, error) {
	t.Helper()
	o, err := NewOpener(bytes.NewReader(archive), passphrase)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(o)
}

func TestSealedExportRoundTrips(t *testing.T) {
	plaintext := []byte("{\"events\":[{\"id\":\"e1\",\"payload\":\"十年记忆\"}]}")
	archive := sealAll(t, "correct horse", plaintext)
	if !IsEncryptedExport(archive) {
		t.Fatal("sealed archive is not recognised as encrypted")
	}
	if bytes.Contains(archive, []byte("十年记忆")) {
		t.Fatal("plaintext survived into the archive")
	}
	got, err := openAll(t, "correct horse", archive)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("round trip = %q, want %q", got, plaintext)
	}
}

func TestSealedExportSpansMultipleChunks(t *testing.T) {
	// Larger than one chunk, so the chunk boundary and the counter nonce are
	// both exercised.
	plaintext := make([]byte, memcryptChunkSize+4096)
	if _, err := rand.Read(plaintext); err != nil {
		t.Fatalf("rand: %v", err)
	}
	got, err := openAll(t, "pw", sealAll(t, "pw", plaintext))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("multi-chunk round trip mismatch: got %d bytes, want %d", len(got), len(plaintext))
	}
}

func TestOpenerHandlesSmallReadBuffer(t *testing.T) {
	plaintext := []byte(strings.Repeat("abc", 1000))
	archive := sealAll(t, "pw", plaintext)
	o, err := NewOpener(bytes.NewReader(archive), "pw")
	if err != nil {
		t.Fatalf("NewOpener: %v", err)
	}
	var out bytes.Buffer
	small := make([]byte, 7)
	for {
		n, err := o.Read(small)
		out.Write(small[:n])
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
	}
	if !bytes.Equal(out.Bytes(), plaintext) {
		t.Fatalf("small-buffer read = %d bytes, want %d", out.Len(), len(plaintext))
	}
}

func TestWrongPassphraseIsRejected(t *testing.T) {
	archive := sealAll(t, "right", []byte("secret"))
	if _, err := openAll(t, "wrong", archive); err == nil {
		t.Fatal("a wrong passphrase decrypted the archive")
	}
}

func TestTruncatedArchiveIsRejected(t *testing.T) {
	archive := sealAll(t, "pw", []byte(strings.Repeat("x", 100)))
	// Drop the tail: without the end marker the reader must not report a clean
	// EOF, or a truncated archive would import as a shorter memory.
	if _, err := openAll(t, "pw", archive[:len(archive)-8]); err == nil {
		t.Fatal("a truncated archive was accepted")
	}
}

func TestTamperedChunkIsRejected(t *testing.T) {
	archive := sealAll(t, "pw", []byte(strings.Repeat("y", 100)))
	tampered := append([]byte(nil), archive...)
	// Flip a byte inside the last chunk's ciphertext.
	tampered[len(tampered)-12] ^= 0xFF
	if _, err := openAll(t, "pw", tampered); err == nil {
		t.Fatal("a tampered archive was accepted")
	}
}

func TestPlainExportIsNotMistakenForSealed(t *testing.T) {
	plain := []byte("{\"events\":[]}")
	if IsEncryptedExport(plain) {
		t.Fatal("a plain export was reported as encrypted")
	}
	if _, err := NewOpener(bytes.NewReader(plain), "pw"); !errors.Is(err, ErrNotEncrypted) {
		t.Fatalf("NewOpener on a plain export = %v, want ErrNotEncrypted", err)
	}
}

func TestEmptyPassphraseIsRejected(t *testing.T) {
	if _, err := NewSealer(io.Discard, ""); err == nil {
		t.Fatal("an empty passphrase was accepted")
	}
}

func TestSamePassphraseProducesDifferentArchives(t *testing.T) {
	plaintext := []byte("same input")
	a := sealAll(t, "pw", plaintext)
	b := sealAll(t, "pw", plaintext)
	if bytes.Equal(a, b) {
		t.Fatal("two seals under one passphrase produced identical bytes; salt or nonce is not random")
	}
}

func TestPeekEncryptedKeepsPlainStreamsIntact(t *testing.T) {
	plain := []byte("{\"events\":[]}")
	r, encrypted := PeekEncrypted(bytes.NewReader(plain))
	if encrypted {
		t.Fatal("a plain export was reported as encrypted")
	}
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("peek consumed bytes: got %q, want %q", got, plain)
	}
}

func TestPeekEncryptedDetectsSealedStream(t *testing.T) {
	archive := sealAll(t, "pw", []byte("payload"))
	r, encrypted := PeekEncrypted(bytes.NewReader(archive))
	if !encrypted {
		t.Fatal("a sealed archive was reported as plain")
	}
	o, err := NewOpener(r, "pw")
	if err != nil {
		t.Fatalf("NewOpener after peek: %v", err)
	}
	got, err := io.ReadAll(o)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != "payload" {
		t.Fatalf("decrypted = %q, want payload", got)
	}
}

func TestOpenerRejectsInvalidChunkSize(t *testing.T) {
	archive := sealAll(t, "pw", []byte("ok"))
	hdrLen := len(memcryptMagic) + memcryptSaltLen + memcryptNoncePrefix
	overhead := uint32(16) // AES-GCM tag
	for _, badSize := range []uint32{0, overhead - 1, uint32(memcryptChunkSize) + overhead + 1, 0xFFFFFFFF} {
		var buf bytes.Buffer
		buf.Write(archive[:hdrLen])
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], badSize)
		buf.Write(lenBuf[:])
		o, err := NewOpener(&buf, "pw")
		if err != nil {
			t.Fatalf("NewOpener(size=%d): %v", badSize, err)
		}
		if _, err := io.ReadAll(o); err == nil {
			t.Fatalf("Opener accepted invalid chunk size %d", badSize)
		}
	}
}
