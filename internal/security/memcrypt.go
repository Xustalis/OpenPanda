// SPDX-License-Identifier: AGPL-3.0-or-later

package security

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Memory export encryption.
//
// The ten-year store is the one artefact a lost laptop actually exposes, so an
// export may be sealed with a passphrase-derived key. The live database is not
// touched: sealing happens around the export stream, which means a wrong
// passphrase costs an unreadable archive and never a corrupt store.
//
// The stream is sealed in fixed chunks rather than buffered whole, because a
// ten-year export can be far larger than it is comfortable to hold in memory.
// Each chunk gets its own nonce built from a random prefix and a counter, so a
// reordered or spliced chunk fails authentication instead of decrypting into
// plausible-looking plaintext. A trailing empty chunk marks the end, which is
// what makes truncation detectable.

const (
	// memcryptMagic identifies a sealed export and its format version. Bumping
	// the suffix means a new format, not a compatible one.
	memcryptMagic = "OPMX1\n"

	memcryptSaltLen     = 16
	memcryptNoncePrefix = 8
	memcryptChunkSize   = 1 << 20
	// memcryptIterations is deliberately slow: the passphrase is the only thing
	// standing between a stolen archive and ten years of memory.
	memcryptIterations = 600_000
	memcryptKeyLen     = 32
)

// ErrPassphraseRequired is returned when an archive is sealed but no
// passphrase was supplied.
var ErrPassphraseRequired = errors.New("security: this memory export is encrypted and needs a passphrase")

// ErrNotEncrypted is returned when OpenWithPassphrase is handed a plain export.
var ErrNotEncrypted = errors.New("security: memory export is not encrypted")

// IsEncryptedExport reports whether blob carries the sealed-export magic.
func IsEncryptedExport(blob []byte) bool {
	return len(blob) >= len(memcryptMagic) && string(blob[:len(memcryptMagic)]) == memcryptMagic
}

// deriveKey turns a passphrase into an AES-256 key. The salt is per archive, so
// two exports under the same passphrase do not share a key.
func deriveKey(passphrase string, salt []byte) ([]byte, error) {
	if passphrase == "" {
		return nil, errors.New("security: empty passphrase")
	}
	key, err := pbkdf2.Key(sha256.New, passphrase, salt, memcryptIterations, memcryptKeyLen)
	if err != nil {
		return nil, fmt.Errorf("security: derive key: %w", err)
	}
	return key, nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("security: aes: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("security: gcm: %w", err)
	}
	return aead, nil
}

// chunkNonce builds the nonce for one chunk: the archive's random prefix
// followed by the chunk counter, so every chunk is sealed under a distinct
// nonce and a chunk cannot be moved to another position.
func chunkNonce(prefix []byte, counter uint32, out []byte) {
	copy(out, prefix)
	binary.BigEndian.PutUint32(out[memcryptNoncePrefix:], counter)
}

// Sealer writes a sealed export. Close must be called: it flushes the last
// partial chunk and appends the end marker that makes truncation detectable.
type Sealer struct {
	w       io.Writer
	aead    cipher.AEAD
	prefix  []byte
	buf     []byte
	counter uint32
	closed  bool
}

// NewSealer starts a sealed export on w. The header (magic, salt, nonce
// prefix) is written immediately so a reader can tell what it is holding.
func NewSealer(w io.Writer, passphrase string) (*Sealer, error) {
	salt := make([]byte, memcryptSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("security: salt: %w", err)
	}
	prefix := make([]byte, memcryptNoncePrefix)
	if _, err := rand.Read(prefix); err != nil {
		return nil, fmt.Errorf("security: nonce prefix: %w", err)
	}
	key, err := deriveKey(passphrase, salt)
	if err != nil {
		return nil, err
	}
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(w, memcryptMagic); err != nil {
		return nil, err
	}
	if _, err := w.Write(salt); err != nil {
		return nil, err
	}
	if _, err := w.Write(prefix); err != nil {
		return nil, err
	}
	return &Sealer{w: w, aead: aead, prefix: prefix, buf: make([]byte, 0, memcryptChunkSize)}, nil
}

// Write buffers plaintext and emits a sealed chunk per full buffer.
func (s *Sealer) Write(p []byte) (int, error) {
	if s.closed {
		return 0, errors.New("security: sealer already closed")
	}
	written := 0
	for len(p) > 0 {
		space := memcryptChunkSize - len(s.buf)
		n := len(p)
		if n > space {
			n = space
		}
		s.buf = append(s.buf, p[:n]...)
		p = p[n:]
		written += n
		if len(s.buf) == memcryptChunkSize {
			if err := s.flush(s.buf); err != nil {
				return written, err
			}
			s.buf = s.buf[:0]
		}
	}
	return written, nil
}

func (s *Sealer) flush(chunk []byte) error {
	nonce := make([]byte, s.aead.NonceSize())
	chunkNonce(s.prefix, s.counter, nonce)
	sealed := s.aead.Seal(nil, nonce, chunk, nil)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(sealed)))
	if _, err := s.w.Write(lenBuf[:]); err != nil {
		return err
	}
	if _, err := s.w.Write(sealed); err != nil {
		return err
	}
	s.counter++
	return nil
}

// Close flushes the remainder and writes the empty end chunk.
func (s *Sealer) Close() error {
	if s.closed {
		return nil
	}
	if len(s.buf) > 0 {
		if err := s.flush(s.buf); err != nil {
			return err
		}
		s.buf = s.buf[:0]
	}
	if err := s.flush(nil); err != nil {
		return err
	}
	s.closed = true
	return nil
}

// PeekEncrypted reports whether r starts with the sealed-export magic, and
// returns a reader that still yields the whole stream — the peek is buffered,
// not consumed. The caller needs this split because the passphrase is only
// knowable after the check: an import must ask for one when, and only when, the
// archive turns out to be sealed.
func PeekEncrypted(r io.Reader) (io.Reader, bool) {
	br := bufio.NewReader(r)
	peek, err := br.Peek(len(memcryptMagic))
	if err != nil || string(peek) != memcryptMagic {
		return br, false
	}
	return br, true
}

// Opener reads a sealed export produced by Sealer.
type Opener struct {
	r       io.Reader
	aead    cipher.AEAD
	prefix  []byte
	counter uint32
	done    bool
	// pending holds the part of a decrypted chunk the caller's buffer could
	// not take, so a small Read buffer still yields the whole stream.
	pending []byte
}

// NewOpener reads the header and prepares to decrypt.
func NewOpener(r io.Reader, passphrase string) (*Opener, error) {
	// Read the magic on its own: a plain export is often shorter than the full
	// header, and reporting it as a truncated header would send the caller
	// looking for a damaged archive that does not exist.
	magic := make([]byte, len(memcryptMagic))
	if _, err := io.ReadFull(r, magic); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, ErrNotEncrypted
		}
		return nil, fmt.Errorf("security: read export header: %w", err)
	}
	if string(magic) != memcryptMagic {
		return nil, ErrNotEncrypted
	}
	rest := make([]byte, memcryptSaltLen+memcryptNoncePrefix)
	if _, err := io.ReadFull(r, rest); err != nil {
		return nil, fmt.Errorf("security: read export header: %w", err)
	}
	salt := rest[:memcryptSaltLen]
	prefix := rest[memcryptSaltLen:]
	key, err := deriveKey(passphrase, salt)
	if err != nil {
		return nil, err
	}
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	return &Opener{r: r, aead: aead, prefix: prefix}, nil
}

// Read returns decrypted plaintext. It reports io.EOF only after the end
// marker; a truncated archive fails authentication instead of ending early.
func (o *Opener) Read(p []byte) (int, error) {
	if len(o.pending) > 0 {
		n := copy(p, o.pending)
		o.pending = o.pending[n:]
		return n, nil
	}
	if o.done {
		return 0, io.EOF
	}
	var lenBuf [4]byte
	if _, err := io.ReadFull(o.r, lenBuf[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, errors.New("security: encrypted export is truncated")
		}
		return 0, err
	}
	size := binary.BigEndian.Uint32(lenBuf[:])
	overhead := uint32(o.aead.Overhead())
	if size < overhead || size > uint32(memcryptChunkSize)+overhead {
		return 0, fmt.Errorf("security: invalid encrypted export chunk size %d", size)
	}
	sealed := make([]byte, size)
	if _, err := io.ReadFull(o.r, sealed); err != nil {
		return 0, errors.New("security: encrypted export is truncated")
	}
	nonce := make([]byte, o.aead.NonceSize())
	chunkNonce(o.prefix, o.counter, nonce)
	plain, err := o.aead.Open(nil, nonce, sealed, nil)
	if err != nil {
		return 0, fmt.Errorf("security: decrypt export chunk %d: wrong passphrase or damaged archive", o.counter)
	}
	o.counter++
	if len(plain) == 0 {
		o.done = true
		return 0, io.EOF
	}
	n := copy(p, plain)
	if n < len(plain) {
		// The caller's buffer is smaller than the chunk; push the rest back by
		// keeping it for the next Read.
		o.pending = plain[n:]
	}
	return n, nil
}
