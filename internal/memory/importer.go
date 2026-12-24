// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
)

const (
	maxImportBytes         = 64 << 20 // 64 MiB hard cap per import stream
	maxImportConversations = 2000     // cap conversations per single cold-start import
)

// ImportReport summarizes a Day-0 cold-start migration or history import.
type ImportReport struct {
	Format            string `json:"format"`
	ImportedFacts     int    `json:"imported_facts"`
	ImportedEpisodes  int    `json:"imported_episodes"`
	SkippedSecrets    int    `json:"skipped_secrets"`
	SkippedDuplicates int    `json:"skipped_duplicates"`
	SkippedEmpty      int    `json:"skipped_empty"`
}

// ImportHermes migrates v0.1.x Hermes personal memory files (USER.md, MEMORY.md,
// and topics/*.md separated by §) idempotently into v0.2.0 structured long-term
// facts with strict S0 secret blocking.
func (s *LongTermStore) ImportHermes(ctx context.Context, hermesDir string) (ImportReport, error) {
	rep := ImportReport{Format: "hermes"}
	h := NewHermes(hermesDir)

	importEntries := func(entries []string, keyPrefix string) {
		for _, raw := range entries {
			text := CleanFragment(raw)
			if IsTrivialFragment(text) {
				rep.SkippedEmpty++
				continue
			}
			if security.ClassifySensitivity(text) == security.SensitivityS0 {
				rep.SkippedSecrets++
				continue
			}
			attrKey := keyPrefix + "." + shortContentHash(text)
			if _, err := s.UpsertFact(ctx, LongTermFact{
				Scope:          "personal",
				AttrKey:        attrKey,
				Content:        text,
				Confidence:     0.9,
				ProvenanceTier: "user_stated",
			}); err == nil {
				rep.ImportedFacts++
			}
		}
	}

	if userMF, err := h.LoadUser(); err == nil {
		importEntries(userMF.Entries, "identity.hermes")
	} else {
		return rep, fmt.Errorf("memory: load hermes USER.md: %w", err)
	}
	if memMF, err := h.LoadMemory(); err == nil {
		importEntries(memMF.Entries, "preference.hermes")
	} else {
		return rep, fmt.Errorf("memory: load hermes MEMORY.md: %w", err)
	}
	if topics, err := h.ListTopics(); err == nil {
		for _, topic := range topics {
			if tmf, terr := h.LoadTopic(topic); terr == nil {
				importEntries(tmf.Entries, "topic."+topic)
			}
		}
	}
	return rep, nil
}

// chatGPTConversation matches OpenAI's official conversations.json export schema.
type chatGPTConversation struct {
	ID         string                 `json:"id"`
	Title      string                 `json:"title"`
	CreateTime float64                `json:"create_time"`
	UpdateTime float64                `json:"update_time"`
	Mapping    map[string]chatGPTNode `json:"mapping"`
}

type chatGPTNode struct {
	ID      string          `json:"id"`
	Message *chatGPTMessage `json:"message"`
}

type chatGPTMessage struct {
	Author struct {
		Role string `json:"role"`
	} `json:"author"`
	CreateTime float64 `json:"create_time"`
	Content    struct {
		Parts []any `json:"parts"`
	} `json:"content"`
}

// ImportChatGPTJSON imports an official ChatGPT conversations.json export as
// FTS5 + semantic-indexed episodes for Day-0 cold-start personal context.
// Strictly blocks S0 secrets and deduplicates re-imports by conversation hash.
func (s *LongTermStore) ImportChatGPTJSON(ctx context.Context, r io.Reader) (ImportReport, error) {
	rep := ImportReport{Format: "chatgpt"}
	raw, err := io.ReadAll(io.LimitReader(r, maxImportBytes))
	if err != nil {
		return rep, err
	}
	var convs []chatGPTConversation
	if err := json.Unmarshal(raw, &convs); err != nil {
		return rep, fmt.Errorf("memory: parse chatgpt conversations.json: %w", err)
	}
	if len(convs) > maxImportConversations {
		convs = convs[:maxImportConversations]
	}

	for _, c := range convs {
		type msgItem struct {
			role string
			text string
			ts   float64
		}
		var msgs []msgItem
		for _, node := range c.Mapping {
			if node.Message == nil {
				continue
			}
			role := strings.ToLower(strings.TrimSpace(node.Message.Author.Role))
			if role != "user" && role != "assistant" {
				continue
			}
			var parts []string
			for _, p := range node.Message.Content.Parts {
				if str, ok := p.(string); ok {
					if t := strings.TrimSpace(str); t != "" {
						parts = append(parts, t)
					}
				}
			}
			if len(parts) == 0 {
				continue
			}
			msgs = append(msgs, msgItem{
				role: role,
				text: strings.Join(parts, " "),
				ts:   node.Message.CreateTime,
			})
		}
		if len(msgs) == 0 && strings.TrimSpace(c.Title) == "" {
			rep.SkippedEmpty++
			continue
		}
		sort.SliceStable(msgs, func(i, j int) bool { return msgs[i].ts < msgs[j].ts })

		var userSnippets, asstSnippets []string
		for _, m := range msgs {
			if security.ClassifySensitivity(m.text) == security.SensitivityS0 {
				rep.SkippedSecrets++
				continue
			}
			if m.role == "user" && len(userSnippets) < 3 {
				userSnippets = append(userSnippets, truncateRunes(m.text, 160))
			} else if m.role == "assistant" && len(asstSnippets) < 2 {
				asstSnippets = append(asstSnippets, truncateRunes(m.text, 160))
			}
		}
		title := strings.TrimSpace(c.Title)
		if security.ClassifySensitivity(title) == security.SensitivityS0 {
			rep.SkippedSecrets++
			continue
		}
		if len(userSnippets) == 0 && len(asstSnippets) == 0 {
			rep.SkippedEmpty++
			continue
		}

		ts := int64(c.CreateTime)
		if ts <= 0 {
			ts = s.now().Unix()
		}
		periodKey := time.Unix(ts, 0).UTC().Format("2006-01-02")
		keySeed := strings.TrimSpace(c.ID)
		if keySeed == "" {
			keySeed = title + "|" + periodKey
		}
		epID := "ep-chatgpt-" + shortContentHash(keySeed)
		if s.episodeExists(ctx, epID) {
			rep.SkippedDuplicates++
			continue
		}

		summary := fmt.Sprintf("[ChatGPT历史导入:%s] %s — 提问焦点：%s",
			periodKey, title, strings.Join(userSnippets, "；"))
		if len(asstSnippets) > 0 {
			summary += " | 关键结论：" + strings.Join(asstSnippets, "；")
		}
		summary = truncateRunes(summary, 650)
		if security.ClassifySensitivity(summary) == security.SensitivityS0 {
			rep.SkippedSecrets++
			continue
		}
		if _, err := s.RecordEpisode(ctx, Episode{
			EpisodeID:      epID,
			Granularity:    "import",
			PeriodKey:      periodKey,
			Summary:        summary,
			GeneratorModel: "import:chatgpt",
			CreatedAt:      ts,
		}); err == nil {
			rep.ImportedEpisodes++
		}
	}
	return rep, nil
}

// claudeConversation matches Anthropic's official conversations.json export schema.
type claudeConversation struct {
	UUID         string          `json:"uuid"`
	Name         string          `json:"name"`
	Summary      string          `json:"summary"`
	CreatedAt    string          `json:"created_at"`
	ChatMessages []claudeMessage `json:"chat_messages"`
}

type claudeMessage struct {
	Sender  string `json:"sender"` // "human" | "assistant"
	Text    string `json:"text"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

// ImportClaudeJSON imports an official Claude conversations.json export as
// FTS5 + semantic-indexed episodes for Day-0 cold-start personal context.
// Strictly blocks S0 secrets and deduplicates re-imports by conversation UUID.
func (s *LongTermStore) ImportClaudeJSON(ctx context.Context, r io.Reader) (ImportReport, error) {
	rep := ImportReport{Format: "claude"}
	raw, err := io.ReadAll(io.LimitReader(r, maxImportBytes))
	if err != nil {
		return rep, err
	}
	var convs []claudeConversation
	if err := json.Unmarshal(raw, &convs); err != nil {
		return rep, fmt.Errorf("memory: parse claude conversations.json: %w", err)
	}
	if len(convs) > maxImportConversations {
		convs = convs[:maxImportConversations]
	}

	for _, c := range convs {
		title := strings.TrimSpace(c.Name)
		if security.ClassifySensitivity(title) == security.SensitivityS0 {
			rep.SkippedSecrets++
			continue
		}
		var humanSnippets, asstSnippets []string
		for _, m := range c.ChatMessages {
			text := strings.TrimSpace(m.Text)
			if text == "" && len(m.Content) > 0 {
				var parts []string
				for _, blk := range m.Content {
					if t := strings.TrimSpace(blk.Text); t != "" {
						parts = append(parts, t)
					}
				}
				text = strings.Join(parts, " ")
			}
			if text == "" {
				continue
			}
			if security.ClassifySensitivity(text) == security.SensitivityS0 {
				rep.SkippedSecrets++
				continue
			}
			sender := strings.ToLower(strings.TrimSpace(m.Sender))
			if sender == "human" && len(humanSnippets) < 3 {
				humanSnippets = append(humanSnippets, truncateRunes(text, 160))
			} else if sender == "assistant" && len(asstSnippets) < 2 {
				asstSnippets = append(asstSnippets, truncateRunes(text, 160))
			}
		}
		cSummary := strings.TrimSpace(c.Summary)
		if security.ClassifySensitivity(cSummary) == security.SensitivityS0 {
			rep.SkippedSecrets++
			cSummary = ""
		}
		if title == "" && cSummary == "" && len(humanSnippets) == 0 && len(asstSnippets) == 0 {
			rep.SkippedEmpty++
			continue
		}

		ts := s.now().Unix()
		if parsed, perr := time.Parse(time.RFC3339, strings.TrimSpace(c.CreatedAt)); perr == nil {
			ts = parsed.Unix()
		}
		periodKey := time.Unix(ts, 0).UTC().Format("2006-01-02")
		keySeed := strings.TrimSpace(c.UUID)
		if keySeed == "" {
			keySeed = title + "|" + periodKey
		}
		epID := "ep-claude-" + shortContentHash(keySeed)
		if s.episodeExists(ctx, epID) {
			rep.SkippedDuplicates++
			continue
		}

		var parts []string
		if title != "" {
			parts = append(parts, title)
		}
		if cSummary != "" {
			parts = append(parts, "摘要："+truncateRunes(cSummary, 220))
		}
		if len(humanSnippets) > 0 {
			parts = append(parts, "提问焦点："+strings.Join(humanSnippets, "；"))
		}
		if len(asstSnippets) > 0 {
			parts = append(parts, "关键结论："+strings.Join(asstSnippets, "；"))
		}
		summary := truncateRunes(fmt.Sprintf("[Claude历史导入:%s] %s", periodKey, strings.Join(parts, " | ")), 650)
		if security.ClassifySensitivity(summary) == security.SensitivityS0 {
			rep.SkippedSecrets++
			continue
		}
		if _, err := s.RecordEpisode(ctx, Episode{
			EpisodeID:      epID,
			Granularity:    "import",
			PeriodKey:      periodKey,
			Summary:        summary,
			GeneratorModel: "import:claude",
			CreatedAt:      ts,
		}); err == nil {
			rep.ImportedEpisodes++
		}
	}
	return rep, nil
}

func (s *LongTermStore) episodeExists(ctx context.Context, episodeID string) bool {
	var id string
	return s.db.QueryRowContext(ctx, `SELECT episode_id FROM memory_episodes WHERE episode_id = ?`, episodeID).Scan(&id) == nil && id != ""
}

func shortContentHash(s string) string {
	norm := strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(s)), " "))
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:6])
}

func truncateRunes(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max]) + "..."
}
