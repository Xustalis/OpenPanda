// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// BrainAuthHeader authenticates cross-subnet /api/assistant/brain* HTTP
	// replication calls using an HMAC-SHA256 signature derived from the mesh
	// network.shared_secret, bounded by timestamp skew and single-use nonces.
	BrainAuthHeader   = "X-Panda-Mesh-Auth"
	brainAuthMaxSkew  = 5 * time.Minute
	brainAuthMaxNonce = 4096
)

func computeBrainHTTPMAC(sharedSecret, tsStr, nonce, method, path string, body []byte) string {
	bodySum := sha256.Sum256(body)
	mac := hmac.New(sha256.New, []byte("openpanda-brain-sync/v1:"+sharedSecret))
	_, _ = mac.Write([]byte(tsStr))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(nonce))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(strings.ToUpper(method)))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(path))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(hex.EncodeToString(bodySum[:])))
	return hex.EncodeToString(mac.Sum(nil))
}

// SignBrainHTTPRequest attaches a replay-protected HMAC-SHA256 header keyed by
// sharedSecret so two paired OpenPanda nodes can sync over Tailscale/HTTPS/LAN
// without manually copying ephemeral panel Bearer tokens.
func SignBrainHTTPRequest(req *http.Request, body []byte, sharedSecret string, now time.Time) {
	sharedSecret = strings.TrimSpace(sharedSecret)
	if req == nil || sharedSecret == "" {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	var nb [12]byte
	_, _ = rand.Read(nb[:])
	nonce := hex.EncodeToString(nb[:])
	tsStr := strconv.FormatInt(now.UTC().Unix(), 10)
	sig := computeBrainHTTPMAC(sharedSecret, tsStr, nonce, req.Method, req.URL.Path, body)
	req.Header.Set(BrainAuthHeader, fmt.Sprintf("v1:%s:%s:%s", tsStr, nonce, sig))
}

// BrainHTTPAuthVerifier validates X-Panda-Mesh-Auth headers with timestamp skew
// checks and bounded single-use nonce replay protection.
type BrainHTTPAuthVerifier struct {
	mu   sync.Mutex
	seen map[string]time.Time
	now  func() time.Time
}

func NewBrainHTTPAuthVerifier() *BrainHTTPAuthVerifier {
	return &BrainHTTPAuthVerifier{
		seen: make(map[string]time.Time),
		now:  time.Now,
	}
}

// Verify returns true iff the request carries a valid, fresh, un-replayed
// X-Panda-Mesh-Auth signature under sharedSecret. Empty sharedSecret fails closed.
func (v *BrainHTTPAuthVerifier) Verify(req *http.Request, body []byte, sharedSecret string) bool {
	sharedSecret = strings.TrimSpace(sharedSecret)
	if req == nil || sharedSecret == "" {
		return false
	}
	raw := strings.TrimSpace(req.Header.Get(BrainAuthHeader))
	if raw == "" {
		return false
	}
	parts := strings.Split(raw, ":")
	if len(parts) != 4 || parts[0] != "v1" {
		return false
	}
	tsStr, nonce, gotHex := parts[1], parts[2], parts[3]
	if len(nonce) < 12 || len(nonce) > 64 || len(gotHex) != 64 {
		return false
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return false
	}
	now := v.now().UTC()
	skew := now.Sub(time.Unix(ts, 0).UTC())
	if skew < -brainAuthMaxSkew || skew > brainAuthMaxSkew {
		return false
	}
	wantHex := computeBrainHTTPMAC(sharedSecret, tsStr, nonce, req.Method, req.URL.Path, body)
	if !hmac.Equal([]byte(strings.ToLower(gotHex)), []byte(wantHex)) {
		return false
	}
	return v.claimNonce(nonce, now)
}

func (v *BrainHTTPAuthVerifier) claimNonce(nonce string, now time.Time) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.seen == nil {
		v.seen = make(map[string]time.Time)
	}
	cutoff := now.Add(-brainAuthMaxSkew)
	if len(v.seen) >= brainAuthMaxNonce {
		for k, at := range v.seen {
			if at.Before(cutoff) {
				delete(v.seen, k)
			}
		}
		if len(v.seen) >= brainAuthMaxNonce {
			// Still full under flood: evict oldest half by timestamp instead
			// of wiping the entire replay window.
			type entry struct {
				k  string
				at time.Time
			}
			oldest := make([]entry, 0, len(v.seen))
			for k, at := range v.seen {
				oldest = append(oldest, entry{k: k, at: at})
			}
			sort.Slice(oldest, func(i, j int) bool {
				return oldest[i].at.Before(oldest[j].at)
			})
			evict := len(oldest) / 2
			if evict < 1 {
				evict = 1
			}
			for i := 0; i < evict; i++ {
				delete(v.seen, oldest[i].k)
			}
		}
	}
	if _, dup := v.seen[nonce]; dup {
		return false
	}
	v.seen[nonce] = now
	return true
}
