// SPDX-License-Identifier: AGPL-3.0-or-later

package channel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestEncodeQRProducesValidMatrixSVGAndTerminalArt(t *testing.T) {
	urls := []string{
		"https://weixin.qq.com/x/cAbCdEfGhIj",
		"https://t.me/MyOpenPandaBot?start=pair_482910",
		"https://accounts.feishu.cn/oauth/v1/app/registration?user_code=ABCD-EFGH&device_code=1234567890abcdef1234567890abcdef",
	}
	for _, u := range urls {
		m, err := EncodeQR(u)
		if err != nil {
			t.Fatalf("EncodeQR(%q): %v", u, err)
		}
		if m.Size < 21 || len(m.Modules) != m.Size {
			t.Fatalf("invalid QR size %d for %q", m.Size, u)
		}
		// Top-left finder pattern center (3,3) must be dark.
		if !m.Modules[3][3] || !m.Modules[0][0] || m.Modules[1][1] {
			t.Fatalf("invalid top-left finder pattern for %q", u)
		}
		svg := m.SVG()
		if !strings.HasPrefix(svg, "<svg ") || !strings.HasSuffix(svg, "</svg>") {
			t.Fatalf("invalid SVG output for %q", u)
		}
		if art := m.TerminalArt(); len(art) == 0 {
			t.Fatalf("empty terminal art for %q", u)
		}
	}
}

func TestTelegramDeepLinkStartPairsAutomatically(t *testing.T) {
	db := testdb.Open(t)
	store := NewStore(db)
	sink := &fakeSink{}
	gw := NewGateway(store, sink, nil)
	drv := &fakeDriver{name: PlatformTelegram}
	gw.Register(drv)

	ctx := context.Background()
	pc, err := store.CreatePairingCode(ctx, PlatformTelegram, 5*time.Minute)
	if err != nil {
		t.Fatalf("CreatePairingCode: %v", err)
	}

	// Simulate user scanning https://t.me/<bot>?start=pair_<code> and tapping Start.
	gw.HandleMessage(ctx, InboundMessage{
		Platform:  PlatformTelegram,
		MessageID: "tg-1",
		ChatID:    "987654",
		UserID:    "987654",
		UserName:  "xenith",
		Text:      "/start pair_" + pc.Code,
	})
	ok, err := store.IsPaired(ctx, PlatformTelegram, "987654", "987654")
	if err != nil || !ok {
		t.Fatalf("expected Telegram deep-link to auto-pair user: ok=%v err=%v", ok, err)
	}
}

func TestWeixinILinkQRAndMessagingFlow(t *testing.T) {
	var sentText string
	var sentCtxTok string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/get_bot_qrcode":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"qrcode":             "qrc_test_1",
				"qrcode_img_content": "https://weixin.qq.com/x/test123",
			})
		case "/ilink/bot/get_qrcode_status":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"status":        "confirmed",
				"bot_token":     "tok_wx_123",
				"ilink_bot_id":  "bot1@im.bot",
				"ilink_user_id": "owner1@im.wechat",
			})
		case "/ilink/bot/getupdates":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ret":             0,
				"get_updates_buf": "cur_2",
				"msgs": []map[string]any{
					{
						"from_user_id":  "owner1@im.wechat",
						"client_msg_id": "wxm_1",
						"message_type":  1,
						"context_token": "ctx_tok_99",
						"item_list": []map[string]any{
							{"type": 1, "text_item": map[string]string{"text": "帮我看看状态"}},
						},
					},
				},
			})
		case "/ilink/bot/sendmessage":
			var req struct {
				Msg struct {
					ContextToken string `json:"context_token"`
					ItemList     []struct {
						TextItem struct {
							Text string `json:"text"`
						} `json:"text_item"`
					} `json:"item_list"`
				} `json:"msg"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			sentCtxTok = req.Msg.ContextToken
			if len(req.Msg.ItemList) > 0 {
				sentText = req.Msg.ItemList[0].TextItem.Text
			}
			_ = json.NewEncoder(w).Encode(map[string]int{"ret": 0})
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	qr, err := StartWeixinQR(ctx, srv.URL)
	if err != nil || qr.QRCode != "qrc_test_1" || qr.QRSVG == "" {
		t.Fatalf("StartWeixinQR = %+v err=%v", qr, err)
	}
	st, err := PollWeixinQR(ctx, srv.URL, qr.QRCode)
	if err != nil || st.Status != "confirmed" || st.BotToken != "tok_wx_123" || st.UserID != "owner1@im.wechat" {
		t.Fatalf("PollWeixinQR = %+v err=%v", st, err)
	}

	drv := NewWeixinDriver(config.WeixinConfig{
		Enabled: true, BotToken: st.BotToken, BotID: st.BotID, BaseURL: srv.URL,
	})
	gotCh := make(chan InboundMessage, 1)
	go func() {
		_ = drv.Start(ctx, func(m InboundMessage) {
			_, _ = drv.SendText(ctx, m.ChatID, "一切正常")
			gotCh <- m
			cancel()
		}, nil)
	}()

	select {
	case m := <-gotCh:
		if m.Platform != PlatformWeixin || m.UserID != "owner1@im.wechat" || m.Text != "帮我看看状态" {
			t.Fatalf("unexpected weixin msg: %+v", m)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for weixin message")
	}
	if sentCtxTok != "ctx_tok_99" || sentText != "一切正常" {
		t.Fatalf("sendmessage got ctx=%q text=%q", sentCtxTok, sentText)
	}
}
