// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import "testing"

func TestChannelsDisabledSkipsValidation(t *testing.T) {
	cfg := Default()
	if cfg.Channels.Enabled {
		t.Fatal("channels should default to disabled")
	}
	cfg.Channels.Feishu.Enabled = true // half-configured, but parent disabled
	if err := cfg.Channels.Validate(); err != nil {
		t.Fatalf("disabled channels should not fail validation: %v", err)
	}
}

func TestChannelsValidateRefusesHalfConfigured(t *testing.T) {
	cases := []struct {
		name string
		cfg  ChannelsConfig
	}{
		{
			name: "feishu missing secret",
			cfg:  ChannelsConfig{Enabled: true, Feishu: FeishuConfig{Enabled: true, AppID: "cli_123"}},
		},
		{
			name: "wecom missing agent_id",
			cfg:  ChannelsConfig{Enabled: true, WeCom: WeComConfig{Enabled: true, CorpID: "ww1", Secret: "sec"}},
		},
		{
			name: "wecom bad callback_listen",
			cfg: ChannelsConfig{
				Enabled: true,
				WeCom: WeComConfig{
					Enabled: true, CorpID: "ww1", AgentID: 1000001, Secret: "sec",
					CallbackListen: "8080",
				},
			},
		},
		{
			name: "qq missing secret",
			cfg:  ChannelsConfig{Enabled: true, QQ: QQConfig{Enabled: true, AppID: "102"}},
		},
		{
			name: "dingtalk missing secret",
			cfg:  ChannelsConfig{Enabled: true, DingTalk: DingTalkConfig{Enabled: true, ClientID: "ding1"}},
		},
		{
			name: "telegram missing token",
			cfg:  ChannelsConfig{Enabled: true, Telegram: TelegramConfig{Enabled: true}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.cfg.Validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestChannelsValidateAcceptsCompleteAndCollectsSecrets(t *testing.T) {
	cfg := ChannelsConfig{
		Enabled:  true,
		Feishu:   FeishuConfig{Enabled: true, AppID: "cli_1", AppSecret: "fs_sec"},
		WeCom:    WeComConfig{Enabled: true, CorpID: "ww1", AgentID: 10001, Secret: "wc_sec", Token: "wc_tok", EncodingAESKey: "aeskey", CallbackListen: "127.0.0.1:7790"},
		QQ:       QQConfig{Enabled: true, AppID: "102", AppSecret: "qq_sec"},
		DingTalk: DingTalkConfig{Enabled: true, ClientID: "dt_id", ClientSecret: "dt_sec"},
		Telegram: TelegramConfig{Enabled: true, BotToken: "tg_tok"},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := cfg.ActivePlatforms(); len(got) != 5 {
		t.Fatalf("ActivePlatforms = %v, want 5", got)
	}
	if got := cfg.Secrets(); len(got) != 7 {
		t.Fatalf("Secrets len = %d, want 7", len(got))
	}
}
