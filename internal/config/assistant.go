// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import "strings"

// AssistantConfig configures OpenPanda v0.2.0 personal assistant capabilities:
// passive external web/IMAP sensory sources, optional local embedding endpoint,
// semantic distillation, and multi-device single-brain peer replication URLs.
type AssistantConfig struct {
	WatchDirs            []string         `yaml:"watch_dirs,omitempty"`
	CalendarDir          string           `yaml:"calendar_dir,omitempty"`
	WatchURLs            []WatchURLConfig `yaml:"watch_urls,omitempty"`
	IMAPAccounts         []IMAPConfig     `yaml:"imap_accounts,omitempty"`
	EmbeddingEndpoint    string           `yaml:"embedding_endpoint,omitempty"`
	EmbeddingModel       string           `yaml:"embedding_model,omitempty"`
	SemanticDistillation *bool            `yaml:"semantic_distillation,omitempty"`
	BrainPeerURLs        []string         `yaml:"brain_peer_urls,omitempty"`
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
