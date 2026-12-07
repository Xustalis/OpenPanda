// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"net/http"
	"net/url"
	"strings"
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

// LocalSemanticEmbedder is a pure-Go, zero-CGO, 100% local semantic embedder
// combining signed character/word n-gram feature projections with bilingual
// concept clusters so cross-lingual and synonymous queries retrieve related
// memories even when literal FTS5 terms do not overlap.
type LocalSemanticEmbedder struct {
	dims int
}

// NewLocalSemanticEmbedder constructs the default zero-CGO local int8 embedder.
func NewLocalSemanticEmbedder() *LocalSemanticEmbedder {
	return &LocalSemanticEmbedder{dims: localEmbedDims}
}

func (e *LocalSemanticEmbedder) ModelTag() string {
	return fmt.Sprintf("local-semantic-int8-v1-%d", e.dims)
}

type conceptCluster struct {
	id   int
	cues []string
}

// Bilingual latent concept anchors (shared across Chinese & English phrasing)
// occupying dedicated low-collision projection dimensions.
var semanticConceptClusters = []conceptCluster{
	{id: 0, cues: []string{"deadline", "ddl", "截止", "到期", "截稿", "最晚", "due date", "交稿"}},
	{id: 1, cues: []string{"competition", "contest", "竞赛", "比赛", "大赛", "赛区", "红头文件", "报名表", "评奖"}},
	{id: 2, cues: []string{"tax", "invoice", "税务", "报税", "发票", "个税", "抵扣", "财税"}},
	{id: 3, cues: []string{"sleep", "tired", "熬夜", "早睡", "睡眠", "失眠", "疲劳", "健康", "体检", "锻炼", "fatigue"}},
	{id: 4, cues: []string{"meeting", "calendar", "schedule", "会议", "日程", "排程", "日历", "评审会", "预约", "档期"}},
	{id: 5, cues: []string{"finance", "budget", "cashflow", "理财", "预算", "现金流", "投资", "报销", "支出", "成本"}},
	{id: 6, cues: []string{"promise", "commit", "承诺", "答应", "约定", "许诺", "拜托", "责任", "人情", "信任"}},
	{id: 7, cues: []string{"concise", "direct", "结论先行", "简洁", "客套", "寒暄", "直给", "废话", "铺垫", "表格"}},
	{id: 8, cues: []string{"deploy", "release", "ship", "上线", "发布", "构建", "部署", "测试", "回归", "修复"}},
	{id: 9, cues: []string{"privacy", "secret", "redact", "隐私", "脱敏", "密钥", "私钥", "安全", "拦截", "隔离"}},
	{id: 10, cues: []string{"robotics", "hardware", "embedded", "机器人", "嵌入式", "传感器", "orangepi", "树莓派", "香橙派", "开发板"}},
	{id: 11, cues: []string{"email", "inbox", "mail", "邮件", "收件箱", "发件", "抄送", "imap", "草稿"}},
	{id: 12, cues: []string{"memory", "vault", "recall", "记忆", "档案", "检索", "日记", "复盘", "周报", "回顾"}},
	{id: 13, cues: []string{"decision", "tradeoff", "risk", "决策", "权衡", "风险", "不可逆", "反例", "期权", "方案"}},
	{id: 14, cues: []string{"contract", "legal", "agreement", "合同", "法律", "协议", "条款", "违约", "排他"}},
	{id: 15, cues: []string{"travel", "flight", "hotel", "出差", "机票", "高铁", "酒店", "行程", "签证"}},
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

	// 1. Project bilingual semantic concepts strongly into dedicated anchors + hashed harmonics.
	for _, cl := range semanticConceptClusters {
		matched := 0
		for _, cue := range cl.cues {
			if strings.Contains(lower, cue) {
				matched++
			}
		}
		if matched > 0 {
			w := 3.5 * (1.0 + 0.35*math.Log1p(float64(matched)))
			acc[cl.id%dims] += w
			acc[(cl.id*17+31)%dims] += w * 0.7
			acc[(cl.id*43+97)%dims] -= w * 0.5
		}
	}

	// 2. Project ASCII word tokens + character 3-grams and Han unigrams/bigrams via signed FNV-1a.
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

// LocalHTTPEmbedder calls a local Ollama or OpenAI-compatible loopback embedding
// endpoint (e.g. http://127.0.0.1:11434/api/embeddings) and falls back cleanly
// to LocalSemanticEmbedder if the local daemon is unavailable.
// Cloud endpoints are refused by default so S1 personal memory never leaves the host.
type LocalHTTPEmbedder struct {
	Endpoint string
	Model    string
	Client   *http.Client
	Fallback Embedder
}

func NewLocalHTTPEmbedder(endpoint, model string) (*LocalHTTPEmbedder, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("memory: invalid local embedding endpoint %q", endpoint)
	}
	host := strings.ToLower(u.Hostname())
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return nil, fmt.Errorf("memory: embedding endpoint %q must be loopback-only to protect S1 personal memory", endpoint)
	}
	if strings.TrimSpace(model) == "" {
		model = "nomic-embed-text"
	}
	return &LocalHTTPEmbedder{
		Endpoint: strings.TrimSpace(endpoint),
		Model:    strings.TrimSpace(model),
		Client:   &http.Client{Timeout: 8 * time.Second},
		Fallback: NewLocalSemanticEmbedder(),
	}, nil
}

func (e *LocalHTTPEmbedder) ModelTag() string {
	return "local-http:" + e.Model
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
	resp, err := e.Client.Do(req)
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
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return e.fallback(ctx, text)
	}
	vec := parsed.Embedding
	if len(vec) == 0 && len(parsed.Data) > 0 {
		vec = parsed.Data[0].Embedding
	}
	if len(vec) == 0 {
		return e.fallback(ctx, text)
	}
	return QuantizeFloat64ToInt8(vec), nil
}

func (e *LocalHTTPEmbedder) fallback(ctx context.Context, text string) ([]byte, error) {
	if e.Fallback != nil {
		return e.Fallback.EmbedInt8(ctx, text)
	}
	return NewLocalSemanticEmbedder().EmbedInt8(ctx, text)
}
