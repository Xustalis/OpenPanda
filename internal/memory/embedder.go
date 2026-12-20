// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
)

// Embedder produces compact int8-quantized semantic vectors for zero-CGO hybrid
// recall without sending S1 personal memory to third-party cloud embedding APIs.
type Embedder interface {
	ModelTag() string
	EmbedInt8(ctx context.Context, text string) ([]byte, error)
}

const localEmbedDims = 256

// LocalSemanticEmbedder is the zero-dependency fallback embedder: a pure-Go,
// zero-CGO signed character/word n-gram projection. It is a degraded lexical
// approximation, not a semantic model — it recalls near-miss spellings and
// morphological variants, and nothing else. Cross-lingual and synonym recall
// needs a real embedding endpoint (LocalHTTPEmbedder); hand-written cue lists
// are deliberately absent so no keyword table hides in the vector path.
type LocalSemanticEmbedder struct {
	dims int
}

// NewLocalSemanticEmbedder constructs the default zero-CGO local int8 embedder.
func NewLocalSemanticEmbedder() *LocalSemanticEmbedder {
	return &LocalSemanticEmbedder{dims: localEmbedDims}
}

func (e *LocalSemanticEmbedder) ModelTag() string {
	return fmt.Sprintf("local-ngram-int8-v1-%d", e.dims)
}

func (e *LocalSemanticEmbedder) EmbedInt8(_ context.Context, text string) ([]byte, error) {
	dims := e.dims
	if dims <= 0 {
		dims = localEmbedDims
	}
	acc := make([]float64, dims)
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return make([]byte, dims), nil
	}

	// Project ASCII word tokens + character 3-grams and Han unigrams/bigrams via signed FNV-1a.
	var latinWord strings.Builder
	var hanRunes []rune
	flushLatin := func() {
		if latinWord.Len() == 0 {
			return
		}
		tok := latinWord.String()
		latinWord.Reset()
		projectFeature(acc, "w:"+tok, 1.4)
		if len(tok) >= 4 {
			for i := 0; i+3 <= len(tok); i++ {
				projectFeature(acc, "g3:"+tok[i:i+3], 0.55)
			}
		}
	}
	flushHan := func() {
		if len(hanRunes) == 0 {
			return
		}
		for i, r := range hanRunes {
			projectFeature(acc, "h1:"+string(r), 0.75)
			if i+1 < len(hanRunes) {
				projectFeature(acc, "h2:"+string(hanRunes[i:i+2]), 1.65)
			}
		}
		hanRunes = hanRunes[:0]
	}

	for _, r := range lower {
		switch {
		case unicode.Is(unicode.Han, r):
			flushLatin()
			hanRunes = append(hanRunes, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushHan()
			latinWord.WriteRune(r)
		default:
			flushLatin()
			flushHan()
		}
	}
	flushLatin()
	flushHan()

	return QuantizeFloat64ToInt8(acc), nil
}

func projectFeature(acc []float64, feat string, weight float64) {
	h := fnv.New64a()
	_, _ = h.Write([]byte(feat))
	sum := h.Sum64()
	idx := int(sum % uint64(len(acc)))
	sign := 1.0
	if (sum>>63)&1 == 1 {
		sign = -1.0
	}
	acc[idx] += sign * weight
}

// QuantizeFloat64ToInt8 L2-normalizes a float vector and quantizes it to signed int8 bytes.
func QuantizeFloat64ToInt8(vec []float64) []byte {
	out := make([]byte, len(vec))
	var sumSq float64
	for _, v := range vec {
		sumSq += v * v
	}
	if sumSq == 0 {
		return out
	}
	invNorm := 1.0 / math.Sqrt(sumSq)
	var maxAbs float64
	normed := make([]float64, len(vec))
	for i, v := range vec {
		nv := v * invNorm
		normed[i] = nv
		if a := math.Abs(nv); a > maxAbs {
			maxAbs = a
		}
	}
	if maxAbs == 0 {
		return out
	}
	scale := 127.0 / maxAbs
	for i, nv := range normed {
		q := int(math.Round(nv * scale))
		if q > 127 {
			q = 127
		} else if q < -127 {
			q = -127
		}
		out[i] = byte(int8(q))
	}
	return out
}

const maxEmbedResponseBytes = 4 << 20 // 4 MiB

type embedCallStatus struct {
	tag      string
	degraded bool
}

// LocalHTTPEmbedder calls a local Ollama or OpenAI-compatible loopback embedding
// endpoint (e.g. http://127.0.0.1:11434/api/embeddings) and falls back cleanly
// to LocalSemanticEmbedder if the local daemon is unavailable.
// Cloud endpoints are refused by default so S1 personal memory never leaves the host.
type LocalHTTPEmbedder struct {
	Endpoint string
	Model    string
	Client   *http.Client
	Fallback Embedder
	// status stores the tag and degraded flag as one immutable snapshot so
	// concurrent callers never observe a torn pair.
	status atomic.Pointer[embedCallStatus]
}

// Degraded reports whether the most recent embedding fell back to the local
// hash embedder. A caller that would rewrite stored vectors must skip while it
// is true: a fallback vector is not a refresh of an endpoint vector, it is a
// different vector space that would replace a good one.
func (e *LocalHTTPEmbedder) Degraded() bool {
	if st := e.status.Load(); st != nil {
		return st.degraded
	}
	return false
}

func refuseEmbedRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

func NewLocalHTTPEmbedder(endpoint, model string) (*LocalHTTPEmbedder, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("memory: invalid local embedding endpoint %q", endpoint)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("memory: embedding endpoint %q must use http or https", endpoint)
	}
	host := strings.ToLower(u.Hostname())
	if host != "localhost" {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return nil, fmt.Errorf("memory: embedding endpoint %q must be loopback-only to protect S1 personal memory", endpoint)
		}
	}
	if strings.TrimSpace(model) == "" {
		model = "nomic-embed-text"
	}
	return &LocalHTTPEmbedder{
		Endpoint: strings.TrimSpace(endpoint),
		Model:    strings.TrimSpace(model),
		Client: &http.Client{
			Timeout:       8 * time.Second,
			CheckRedirect: refuseEmbedRedirect,
		},
		Fallback: NewLocalSemanticEmbedder(),
	}, nil
}

func (e *LocalHTTPEmbedder) ModelTag() string {
	if st := e.status.Load(); st != nil && st.tag != "" {
		return st.tag
	}
	return "local-http:" + e.Model
}

func (e *LocalHTTPEmbedder) fallbackTag() string {
	if e.Fallback != nil {
		return e.Fallback.ModelTag()
	}
	return NewLocalSemanticEmbedder().ModelTag()
}

func (e *LocalHTTPEmbedder) httpClient() *http.Client {
	if e.Client == nil {
		return &http.Client{
			Timeout:       8 * time.Second,
			CheckRedirect: refuseEmbedRedirect,
		}
	}
	if e.Client.CheckRedirect == nil {
		cp := *e.Client
		cp.CheckRedirect = refuseEmbedRedirect
		return &cp
	}
	return e.Client
}

func (e *LocalHTTPEmbedder) EmbedInt8(ctx context.Context, text string) ([]byte, error) {
	body, _ := json.Marshal(map[string]any{
		"model":  e.Model,
		"prompt": text,
		"input":  text,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.Endpoint, bytes.NewReader(body))
	if err != nil {
		return e.fallback(ctx, text)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.httpClient().Do(req)
	if err != nil {
		return e.fallback(ctx, text)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return e.fallback(ctx, text)
	}
	var parsed struct {
		Embedding []float64 `json:"embedding"`
		Data      []struct {
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxEmbedResponseBytes)).Decode(&parsed); err != nil {
		return e.fallback(ctx, text)
	}
	vec := parsed.Embedding
	if len(vec) == 0 && len(parsed.Data) > 0 {
		vec = parsed.Data[0].Embedding
	}
	if len(vec) == 0 {
		return e.fallback(ctx, text)
	}
	e.status.Store(&embedCallStatus{tag: "local-http:" + e.Model, degraded: false})
	return QuantizeFloat64ToInt8(vec), nil
}

func (e *LocalHTTPEmbedder) fallback(ctx context.Context, text string) ([]byte, error) {
	e.status.Store(&embedCallStatus{tag: e.fallbackTag(), degraded: true})
	if e.Fallback != nil {
		return e.Fallback.EmbedInt8(ctx, text)
	}
	return NewLocalSemanticEmbedder().EmbedInt8(ctx, text)
}
