// SPDX-License-Identifier: AGPL-3.0-or-later

package channel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
)

func TestQQDriverHelpersAndPathEscape(t *testing.T) {
	if got := parseQQExpiresIn("7200"); got != 7140*time.Second {
		t.Fatalf("parseQQExpiresIn(string) = %v, want %v", got, 7140*time.Second)
	}
	if got := parseQQExpiresIn(float64(10)); got != qqMinTokenTTL {
		t.Fatalf("parseQQExpiresIn(small) = %v, want %v", got, qqMinTokenTTL)
	}
	if got := parseQQExpiresIn(nil); got != qqDefaultTokenTTL {
		t.Fatalf("parseQQExpiresIn(nil) = %v, want %v", got, qqDefaultTokenTTL)
	}

	if err := validateQQGatewayURL("wss://api.sgroup.qq.com/websocket"); err != nil {
		t.Fatalf("wss gateway rejected: %v", err)
	}
	if err := validateQQGatewayURL("ws://127.0.0.1:8080/ws"); err != nil {
		t.Fatalf("loopback ws gateway rejected: %v", err)
	}
	if err := validateQQGatewayURL("ws://api.sgroup.qq.com/websocket"); err == nil {
		t.Fatal("non-loopback ws:// gateway must be rejected")
	}

	var gotRawPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/getAppAccessToken":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok1", "expires_in": "3600"})
		default:
			gotRawPath = r.URL.EscapedPath()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "msg1"})
		}
	}))
	defer srv.Close()

	drv := NewQQDriver(config.QQConfig{AppID: "1", AppSecret: "s", APIBaseURL: srv.URL})
	if _, err := drv.SendText(context.Background(), "user/../../admin", "hi"); err != nil {
		t.Fatalf("SendText: %v", err)
	}
	want := "/v2/users/user%2F..%2F..%2Fadmin/messages"
	if gotRawPath != want {
		t.Fatalf("SendText escaped path = %q, want %q", gotRawPath, want)
	}
}
