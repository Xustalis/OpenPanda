// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"os"
	"strings"
)

// AssistantConfig configures OpenPanda v0.2.0 personal assistant capabilities:
// passive external web/IMAP sensory sources, optional local embedding endpoint,
// semantic distillation, and cross-subnet single-brain memory & Vault sync.
type AssistantConfig struct {
	WatchDirs            []string           `yaml:"watch_dirs,omitempty"`
	CalendarDir          string             `yaml:"calendar_dir,omitempty"`
	WatchURLs            []WatchURLConfig   `yaml:"watch_urls,omitempty"`
	RSSFeeds             []RSSFeedConfig    `yaml:"rss_feeds,omitempty"`
	VaultMounts          []VaultMountConfig `yaml:"vault_mounts,omitempty"`
	IMAPAccounts         []IMAPConfig       `yaml:"imap_accounts,omitempty"`
	EmbeddingEndpoint    string             `yaml:"embedding_endpoint,omitempty"`
	EmbeddingModel       string             `yaml:"embedding_model,omitempty"`
	SemanticDistillation *bool              `yaml:"semantic_distillation,omitempty"`
	BrainPeerURLs        []string           `yaml:"brain_peer_urls,omitempty"`
	BrainPeers           []BrainPeerConfig  `yaml:"brain_peers,omitempty"`
	BrainSyncToken       string             `yaml:"brain_sync_token,omitempty"`
	BrainSyncTokenEnv    string             `yaml:"brain_sync_token_env,omitempty"`
	Autonomy             AutonomyConfig     `yaml:"autonomy,omitempty"`
	QueryExpansion       *bool              `yaml:"query_expansion,omitempty"`
}

// BrainPeerConfig describes one remote OpenPanda panel endpoint (e.g. Tailscale,
// WireGuard, LAN, or HTTPS reverse proxy) participating in cross-subnet memory
// and Open Vault replication.
type BrainPeerConfig struct {
	Name     string `yaml:"name,omitempty"`
	URL      string `yaml:"url"`
	Token    string `yaml:"token,omitempty"`
	TokenEnv string `yaml:"token_env,omitempty"`
}

// RSSFeedConfig describes one macro worldview RSS/Atom feed subscribed by the
// assistant for strategic horizon awareness (Strategic Horizon / 大局观).
type RSSFeedConfig struct {
	URL   string `yaml:"url"`
	Label string `yaml:"label,omitempty"`
	Topic string `yaml:"topic,omitempty"`
}

// VaultMountConfig mounts an external Obsidian (or plain Markdown) vault for
// incremental indexing and optional conflict-safe bidirectional co-editing.
type VaultMountConfig struct {
	Path  string `yaml:"path"`
	Mode  string `yaml:"mode,omitempty"` // "read_only" (default) | "read_write"
	Label string `yaml:"label,omitempty"`
	Sync  bool   `yaml:"sync,omitempty"` // opt-in cross-device sync for matching read_write mount labels
}

// WatchURLConfig describes one read-only HTTP/HTTPS URL watched by WebWatcher
// using ETag / Last-Modified / SHA-256 diffing (0-token when unchanged).
type WatchURLConfig struct {
	URL   string `yaml:"url"`
	Label string `yaml:"label,omitempty"`
}

// IMAPConfig describes one read-only IMAP mailbox polled via RFC 3501 EXAMINE +
// BODY.PEEK (never marking messages as \Seen). Password is read from PasswordEnv
// at runtime so credentials never sit in plaintext inside config.yaml.
type IMAPConfig struct {
	Host        string `yaml:"host"`
	Port        int    `yaml:"port,omitempty"`
	Username    string `yaml:"username"`
	PasswordEnv string `yaml:"password_env"`
	Folder      string `yaml:"folder,omitempty"`
}

// SemanticDistillationExplicit reports whether the user explicitly set
// assistant.semantic_distillation and what value they chose.
func (a AssistantConfig) SemanticDistillationExplicit() (enabled bool, explicit bool) {
	if a.SemanticDistillation == nil {
		return true, false
	}
	return *a.SemanticDistillation, true
}

// QueryExpansionExplicit reports whether the user explicitly set
// assistant.query_expansion and what value they chose. Unset means on: the
// engine still needs a light model slot before it spends a call.
func (a AssistantConfig) QueryExpansionExplicit() (enabled bool, explicit bool) {
	if a.QueryExpansion == nil {
		return true, false
	}
	return *a.QueryExpansion, true
}

// EffectiveWatchDirs returns trimmed non-empty extra watch directories.
func (a AssistantConfig) EffectiveWatchDirs() []string {
	var out []string
	for _, d := range a.WatchDirs {
		if t := strings.TrimSpace(d); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// EffectiveBrainPeers returns deduplicated HTTP peer targets combining structured
// assistant.brain_peers with legacy assistant.brain_peer_urls, resolving token_env
// at runtime without persisting credentials in plaintext YAML.
func (a AssistantConfig) EffectiveBrainPeers() []BrainPeerConfig {
	defaultTok := strings.TrimSpace(a.BrainSyncToken)
	if defaultTok == "" && strings.TrimSpace(a.BrainSyncTokenEnv) != "" {
		defaultTok = strings.TrimSpace(os.Getenv(strings.TrimSpace(a.BrainSyncTokenEnv)))
	}
	seen := make(map[string]bool)
	var out []BrainPeerConfig
	for _, p := range a.BrainPeers {
		u := strings.TrimRight(strings.TrimSpace(p.URL), "/")
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		tok := strings.TrimSpace(p.Token)
		if tok == "" && strings.TrimSpace(p.TokenEnv) != "" {
			tok = strings.TrimSpace(os.Getenv(strings.TrimSpace(p.TokenEnv)))
		}
		if tok == "" {
			tok = defaultTok
		}
		out = append(out, BrainPeerConfig{
			Name:  strings.TrimSpace(p.Name),
			URL:   u,
			Token: tok,
		})
	}
	for _, raw := range a.BrainPeerURLs {
		u := strings.TrimRight(strings.TrimSpace(raw), "/")
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		out = append(out, BrainPeerConfig{
			URL:   u,
			Token: defaultTok,
		})
	}
	return out
}
