// SPDX-License-Identifier: AGPL-3.0-or-later

package intake

import (
	"strings"
	"testing"
)

func TestExtractIMAPBodyPreviewPreservesChineseAndSkipsBase64(t *testing.T) {
	cnParagraph := "这是一段没有空格的长中文邮件正文内容用于验证预览提取逻辑不会错误地将其当作编码块丢弃掉"
	b64Blob := strings.Repeat("QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo0NTY3ODkw+/==", 2)

	if len(cnParagraph) < 60 {
		t.Fatalf("test fixture too short in bytes: %d", len(cnParagraph))
	}
	if len([]rune(cnParagraph)) < 20 {
		t.Fatalf("test fixture too short in runes: %d", len([]rune(cnParagraph)))
	}
	if len(b64Blob) < 60 {
		t.Fatalf("base64 fixture too short: %d", len(b64Blob))
	}

	lines := []string{
		"* 1 FETCH (BODY[TEXT] {256}",
		b64Blob,
		cnParagraph,
		")",
	}
	got := extractIMAPBodyPreview(lines)
	if !strings.Contains(got, cnParagraph) {
		t.Fatalf("Chinese paragraph was dropped from preview: %q", got)
	}
	if strings.Contains(got, "QUJDREVGR0h") {
		t.Fatalf("base64 blob leaked into preview: %q", got)
	}
}
