// SPDX-License-Identifier: AGPL-3.0-or-later

package security

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

// Redact scrubs credential assignments, bearer/basic auth headers, recognizable
// provider keys and PEM private keys from diagnostic text.
func Redact(s string) string {
	// Scrub the whole PEM before a named assignment can consume its header.
	s = bareCredential.ReplaceAllString(s, "[redacted]")
	s = authSchemeRe.ReplaceAllString(s, `${1}[redacted]`)
	s = kvSecretRe.ReplaceAllStringFunc(s, func(match string) string {
		if strings.EqualFold(match, "credential: no") || isAuthSchemePrefix(match) {
			return match
		}
		prefix := kvSecretRe.FindStringSubmatchIndex(match)
		return match[:prefix[3]] + "[redacted]"
	})
	s = kvSecretQuotedRe.ReplaceAllStringFunc(s, func(match string) string {
		if isAuthSchemePrefix(match) {
			return match
		}
		return kvSecretQuotedRe.ReplaceAllString(match, `${1}[redacted]${2}`)
	})
	return bearerRe.ReplaceAllString(s, `${1}[redacted]`)
}

// providerSecretPatterns is the single source of truth for recognizable
// provider/token secret formats shared by Redact and ClassifySensitivity.
var providerSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`),
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9_]{20,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{22,}\b`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`),
	regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`),
	regexp.MustCompile(`\b[rs]k_(?:live|test)_[0-9A-Za-z]{16,}\b`),
}

var bareCredential = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9_]{20,}|github_pat_[A-Za-z0-9_]{22,}|(?:AKIA|ASIA)[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{35}|xox[baprs]-[0-9A-Za-z-]{10,}|[rs]k_(?:live|test)_[0-9A-Za-z]{16,})\b|(?s:-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY-----.*?(?:-----END (?:[A-Z0-9]+ )*PRIVATE KEY-----|$))`)
var secretField = regexp.MustCompile(`(?i)(?:^|[_-])(?:api[_-]?key|apikey|access[_-]?token|accesstoken|refresh[_-]?token|refreshtoken|client[_-]?secret|clientsecret|private[_-]?key|privatekey|secret|password|passwd|token|credential|cookie|authorization|session[_-]?id)$`)

// isAuthSchemePrefix preserves the "Bearer"/"Basic" scheme label in
// "authorization: Bearer <tok>" so authSchemeRe/bearerRe redact the token
// without masking the scheme name itself.
func isAuthSchemePrefix(match string) bool {
	lower := strings.ToLower(match)
	if !strings.Contains(lower, "authorization") {
		return false
	}
	return strings.Contains(lower, "bearer") || strings.Contains(lower, "basic")
}

// RedactJSON preserves number precision and only re-encodes records that contain secrets.
func RedactJSON(raw []byte) []byte {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return []byte(Redact(string(raw)))
	}
	if !scrubJSON(&v) {
		return raw
	}
	out, _ := json.Marshal(v)
	return out
}

func scrubJSON(v *any) bool {
	changed := false
	switch x := (*v).(type) {
	case string:
		clean := Redact(x)
		*v = clean
		return clean != x
	case []any:
		for i := range x {
			if scrubJSON(&x[i]) {
				changed = true
			}
		}
	case map[string]any:
		for k, item := range x {
			if _, ok := item.(string); ok && secretField.MatchString(k) {
				x[k] = "[redacted]"
				changed = true
				continue
			}
			if scrubJSON(&item) {
				x[k] = item
				changed = true
			}
		}
	}
	return changed
}

const secretKeyAlt = `api[_-]?key|apikey|access[_-]?token|accesstoken|refresh[_-]?token|refreshtoken|client[_-]?secret|clientsecret|private[_-]?key|privatekey|secret|token|password|passwd|credential|cookie|session[_-]?id|authorization`

// kvSecretRe matches credential-named keys followed by "=" or ":" and a single
// unquoted value token, e.g. `ANTHROPIC_API_KEY=sk-...` or `token=xyz`. The key
// token is matched without a leading word boundary so embedded names like
// `ANTHROPIC_API_KEY` (where "API_KEY" follows an underscore) are caught.
var kvSecretRe = regexp.MustCompile(`(?i)((?:` + secretKeyAlt + `)[a-z0-9_-]*\s*[=:]\s*)[^\s,;"']+`)

// kvSecretQuotedRe matches the JSON/YAML form where the value is quoted
// (`"api_key": "sk-..."`), which kvSecretRe misses because its value token
// excludes quotes. The surrounding quotes are captured and preserved so the
// scrubbed output stays well-formed.
var kvSecretQuotedRe = regexp.MustCompile(`(?i)((?:` + secretKeyAlt + `)[a-z0-9_-]*["']?\s*[=:]\s*["'])[^"']*(["'])`)

// authSchemeRe scrubs Basic and Bearer tokens inside Authorization headers.
var authSchemeRe = regexp.MustCompile(`(?i)(\bauthorization["']?\s*[:=]\s*["']?(?:bearer|basic)\s+)[^\s,;"']+`)

// bearerRe matches a standalone Bearer token: `Bearer <token>`.
var bearerRe = regexp.MustCompile(`(?i)(\bbearer\s+)[^\s,;"']+`)
