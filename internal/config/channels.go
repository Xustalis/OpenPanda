// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// ChannelsConfig configures outbound-first IM channels (Feishu WS, WeCom /
// WeChat interop, QQ Bot WS, DingTalk Stream, Telegram long-polling) that let
// the paired owner control OpenPanda from a phone. Inert while Enabled is
// false, which is the default.
type ChannelsConfig struct {
	Enabled  bool           `yaml:"enabled" json:"enabled"`
	Weixin   WeixinConfig   `yaml:"weixin,omitempty" json:"weixin,omitempty"`
	Feishu   FeishuConfig   `yaml:"feishu,omitempty" json:"feishu,omitempty"`
	WeCom    WeComConfig    `yaml:"wecom,omitempty" json:"wecom,omitempty"`
	QQ       QQConfig       `yaml:"qq,omitempty" json:"qq,omitempty"`
	DingTalk DingTalkConfig `yaml:"dingtalk,omitempty" json:"dingtalk,omitempty"`
	Telegram TelegramConfig `yaml:"telegram,omitempty" json:"telegram,omitempty"`
}

// WeixinConfig configures a personal WeChat bot via Tencent's official iLink
// Bot API (QR code scan login + HTTP long-polling, no WeCom or public IP
// required).
type WeixinConfig struct {
	Enabled     bool   `yaml:"enabled" json:"enabled"`
	BotToken    string `yaml:"bot_token,omitempty" json:"bot_token,omitempty"`
	BotID       string `yaml:"bot_id,omitempty" json:"bot_id,omitempty"`
	OwnerUserID string `yaml:"owner_user_id,omitempty" json:"owner_user_id,omitempty"`
	BaseURL     string `yaml:"base_url,omitempty" json:"base_url,omitempty"`
}

// FeishuConfig configures a Feishu / Lark bot over official WebSocket long
// connection (no public IP required).
type FeishuConfig struct {
	Enabled   bool   `yaml:"enabled" json:"enabled"`
	AppID     string `yaml:"app_id,omitempty" json:"app_id,omitempty"`
	AppSecret string `yaml:"app_secret,omitempty" json:"app_secret,omitempty"`
	// Domain selects Feishu ("feishu", default) or international Lark ("lark"),
	// or an explicit https:// base URL for tests/self-hosted relays.
	Domain string `yaml:"domain,omitempty" json:"domain,omitempty"`
}

// WeComConfig configures an Enterprise WeChat (WeCom) app with WeChat plugin
// interop. Callback mode listens on CallbackListen (default loopback) and
// verifies official SHA1 signatures + AES-256-CBC encryption.
type WeComConfig struct {
	Enabled        bool   `yaml:"enabled" json:"enabled"`
	CorpID         string `yaml:"corp_id,omitempty" json:"corp_id,omitempty"`
	AgentID        int    `yaml:"agent_id,omitempty" json:"agent_id,omitempty"`
	Secret         string `yaml:"secret,omitempty" json:"secret,omitempty"`
	Token          string `yaml:"token,omitempty" json:"token,omitempty"`
	EncodingAESKey string `yaml:"encoding_aes_key,omitempty" json:"encoding_aes_key,omitempty"`
	CallbackListen string `yaml:"callback_listen,omitempty" json:"callback_listen,omitempty"`
	CallbackPath   string `yaml:"callback_path,omitempty" json:"callback_path,omitempty"`
	APIBaseURL     string `yaml:"api_base_url,omitempty" json:"api_base_url,omitempty"`
}

// QQConfig configures an official QQ Bot over WebSocket v2 (no public IP
// required).
type QQConfig struct {
	Enabled   bool   `yaml:"enabled" json:"enabled"`
	AppID     string `yaml:"app_id,omitempty" json:"app_id,omitempty"`
	AppSecret string `yaml:"app_secret,omitempty" json:"app_secret,omitempty"`
	Sandbox   bool   `yaml:"sandbox,omitempty" json:"sandbox,omitempty"`
	// APIBaseURL overrides the default QQ Open Platform base URL for tests.
	APIBaseURL string `yaml:"api_base_url,omitempty" json:"api_base_url,omitempty"`
}

// DingTalkConfig configures a DingTalk bot over official Stream WebSocket
// mode (no public IP required).
type DingTalkConfig struct {
	Enabled      bool   `yaml:"enabled" json:"enabled"`
	ClientID     string `yaml:"client_id,omitempty" json:"client_id,omitempty"`
	ClientSecret string `yaml:"client_secret,omitempty" json:"client_secret,omitempty"`
	APIBaseURL   string `yaml:"api_base_url,omitempty" json:"api_base_url,omitempty"`
}

// TelegramConfig configures a Telegram bot over getUpdates long-polling (no
// public IP required).
type TelegramConfig struct {
	Enabled    bool   `yaml:"enabled" json:"enabled"`
	BotToken   string `yaml:"bot_token,omitempty" json:"bot_token,omitempty"`
	APIBaseURL string `yaml:"api_base_url,omitempty" json:"api_base_url,omitempty"`
}

// ActivePlatforms returns the names of enabled platform drivers in canonical
// order.
func (c ChannelsConfig) ActivePlatforms() []string {
	var out []string
	if c.Weixin.Enabled {
		out = append(out, "weixin")
	}
	if c.Feishu.Enabled {
		out = append(out, "feishu")
	}
	if c.WeCom.Enabled {
		out = append(out, "wecom")
	}
	if c.QQ.Enabled {
		out = append(out, "qq")
	}
	if c.DingTalk.Enabled {
		out = append(out, "dingtalk")
	}
	if c.Telegram.Enabled {
		out = append(out, "telegram")
	}
	return out
}

// Secrets returns all non-empty channel credentials so callers can register
// them with log redaction.
func (c ChannelsConfig) Secrets() []string {
	candidates := []string{
		c.Weixin.BotToken,
		c.Feishu.AppSecret,
		c.WeCom.Secret,
		c.WeCom.Token,
		c.WeCom.EncodingAESKey,
		c.QQ.AppSecret,
		c.DingTalk.ClientSecret,
		c.Telegram.BotToken,
	}
	var out []string
	for _, s := range candidates {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

// Validate refuses half-configured enabled channels so misconfiguration fails
// fast at startup instead of silently dropping mobile messages.
func (c ChannelsConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	if c.Weixin.Enabled {
		if strings.TrimSpace(c.Weixin.BotToken) == "" {
			return fmt.Errorf("config: channels.weixin requires bot_token when enabled (scan QR code to connect)")
		}
	}
	if c.Feishu.Enabled {
		if strings.TrimSpace(c.Feishu.AppID) == "" || strings.TrimSpace(c.Feishu.AppSecret) == "" {
			return fmt.Errorf("config: channels.feishu requires app_id and app_secret when enabled")
		}
	}
	if c.WeCom.Enabled {
		if strings.TrimSpace(c.WeCom.CorpID) == "" || strings.TrimSpace(c.WeCom.Secret) == "" || c.WeCom.AgentID <= 0 {
			return fmt.Errorf("config: channels.wecom requires corp_id, agent_id (>0), and secret when enabled")
		}
		if listen := strings.TrimSpace(c.WeCom.CallbackListen); listen != "" {
			if _, _, err := net.SplitHostPort(listen); err != nil {
				return fmt.Errorf("config: channels.wecom.callback_listen %q must be host:port: %w", listen, err)
			}
		}
	}
	if c.QQ.Enabled {
		if strings.TrimSpace(c.QQ.AppID) == "" || strings.TrimSpace(c.QQ.AppSecret) == "" {
			return fmt.Errorf("config: channels.qq requires app_id and app_secret when enabled")
		}
	}
	if c.DingTalk.Enabled {
		if strings.TrimSpace(c.DingTalk.ClientID) == "" || strings.TrimSpace(c.DingTalk.ClientSecret) == "" {
			return fmt.Errorf("config: channels.dingtalk requires client_id and client_secret when enabled")
		}
	}
	if c.Telegram.Enabled {
		if strings.TrimSpace(c.Telegram.BotToken) == "" {
			return fmt.Errorf("config: channels.telegram requires bot_token when enabled")
		}
	}
	return nil
}

// UpdateChannelsSection persists the channels: section in path while
// preserving all other sections and comments.
func UpdateChannelsSection(path string, ch ChannelsConfig) error {
	if err := ch.Validate(); err != nil {
		return err
	}
	var root yaml.Node
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := yaml.Unmarshal(data, &root); err != nil {
			return fmt.Errorf("parse config %s: %w", path, err)
		}
		if len(root.Content) == 0 || root.Content[0].Kind != yaml.MappingNode {
			return fmt.Errorf("config %s: not a YAML mapping", path)
		}
	case os.IsNotExist(err):
		doc := Default()
		doc.Channels = ch
		out, err := yaml.Marshal(doc)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		return writeConfigFile(path, out)
	default:
		return fmt.Errorf("read config %s: %w", path, err)
	}

	var chNode yaml.Node
	if err := chNode.Encode(ch); err != nil {
		return fmt.Errorf("encode channels config: %w", err)
	}
	top := root.Content[0]
	replaced := false
	for i := 0; i+1 < len(top.Content); i += 2 {
		if top.Content[i].Value == "channels" {
			top.Content[i+1] = &chNode
			replaced = true
			break
		}
	}
	if !replaced {
		top.Content = append(top.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "channels"},
			&chNode,
		)
	}
	out, err := yaml.Marshal(&root)
	if err != nil {
		return fmt.Errorf("marshal config %s: %w", path, err)
	}
	return writeConfigFile(path, out)
}
