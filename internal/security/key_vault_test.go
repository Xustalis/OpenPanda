// SPDX-License-Identifier: AGPL-3.0-or-later

package security

import (
	"strings"
	"testing"
)

func TestRedactKeyValue(t *testing.T) {
	cases := map[string]string{
		"ANTHROPIC_API_KEY=sk-test-123":              "ANTHROPIC_API_KEY=[redacted]",
		"ANTHROPIC_API_KEY=sk-test-123 more text":    "ANTHROPIC_API_KEY=[redacted] more text",
		"token=xyz,next=1":                           "token=[redacted],next=1",
		"authorization: Bearer abc.def.ghi trailing": "authorization: Bearer [redacted] trailing",
		`{"api_key": "sk-json-123"}`:                 `{"api_key": "[redacted]"}`,
		`{"secret": "s3cr3t", "next": 1}`:            `{"secret": "[redacted]", "next": 1}`,
		`token: "quoted value here"`:                 `token: "[redacted]"`,
	}
	for in, want := range cases {
		if got := Redact(in); got != want {
			t.Fatalf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRedactBearerToken(t *testing.T) {
	got := Redact(`{"authorization":"Bearer eyJhbGciOiJIUzI1NiJ9.abc.def"}`)
	if strings.Contains(got, "eyJhbGci") {
		t.Fatalf("bearer token not redacted: %q", got)
	}
	if !strings.Contains(got, "Bearer [redacted]") {
		t.Fatalf("expected Bearer [redacted], got %q", got)
	}
}

func TestRedactLeavesNormalText(t *testing.T) {
	in := "exit status 1: command not found"
	if got := Redact(in); got != in {
		t.Fatalf("Redact(%q) = %q, want unchanged", in, got)
	}
}

func TestRedactJSONCredentialValues(t *testing.T) {
	if got := Redact("secret=-----BEGIN PRIVATE KEY-----\nprivate-data\n-----END PRIVATE KEY----- after"); got != "secret=[redacted] after" {
		t.Fatal(got)
	}
	raw := []byte(`{"n":9007199254740993,"items":["Invalid API key: sk-ant-api03-abcdefghijklmnop"],"password":"short"}`)
	got := string(RedactJSON(raw))
	for _, want := range []string{"9007199254740993", "Invalid API key: [redacted]", `"password":"[redacted]"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
	if got := Redact("-----BEGIN PRIVATE KEY-----\nprivate-data\n-----END PRIVATE KEY----- after"); got != "[redacted] after" {
		t.Fatal(got)
	}
}

func TestRedactUnifiedSecretPatterns(t *testing.T) {
	secrets := []string{
		"github_pat_11ABCDEFG0123456789_abcdef",
		"ASIAIOSFODNN7EXAMPLE",
		"AIzaSyDaGmWKa4JsXZ-HjGw7ISLn_3namBGewQe",
		"xoxb-1234567890-abcdef",
		"sk_live_0123456789abcdef",
		"rk_test_0123456789abcdef",
		"ghp_0123456789abcdefghij",
		"Authorization: Basic dXNlcjpwYXNz",
		`apiKey="my-secret-key-123456"`,
		`accessToken=tok_123456789012`,
		`refreshToken=ref_123456789012`,
		`clientSecret=cls_123456789012`,
		`cookie=session_value_12345`,
		`private_key=my_private_key_val`,
	}
	for _, s := range secrets {
		got := Redact(s)
		if !strings.Contains(got, "[redacted]") {
			t.Errorf("Redact(%q) = %q, did not redact secret", s, got)
		}
	}
	// JSON camelCase keys and cookie/authorization fields.
	raw := []byte(`{"apiKey":"abc","accessToken":"def","refreshToken":"ghi","clientSecret":"jkl","cookie":"mno","authorization":"pqr"}`)
	gotJSON := string(RedactJSON(raw))
	for _, leak := range []string{`"abc"`, `"def"`, `"ghi"`, `"jkl"`, `"mno"`, `"pqr"`} {
		if strings.Contains(gotJSON, leak) {
			t.Errorf("RedactJSON leaked %s in %s", leak, gotJSON)
		}
	}
}
