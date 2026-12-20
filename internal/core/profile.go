// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Xustalis/OpenPanda/internal/util"
)

// DefaultDisplayName is the default human-friendly name every Panda node starts with.
const DefaultDisplayName = "Panda"

// NodeProfile is the personalized identity card ("name + one-line bio") for one
// OpenPanda node, replacing hardware-concatenated labels like "MacBook-Panda".
type NodeProfile struct {
	NodeID      string    `json:"node_id"`
	DisplayName string    `json:"display_name"`
	Bio         string    `json:"bio"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// GetNodeProfile returns the local node's identity card, defaulting DisplayName
// to "Panda" and Bio to "" when not yet personalized.
func (c *Core) GetNodeProfile(ctx context.Context) (NodeProfile, error) {
	nodeID := "local"
	if c != nil && strings.TrimSpace(c.nodeID) != "" {
		nodeID = strings.TrimSpace(c.nodeID)
	}
	p := NodeProfile{
		NodeID:      nodeID,
		DisplayName: DefaultDisplayName,
	}
	if c == nil || c.db == nil {
		return p, nil
	}
	var updatedUnix int64
	err := c.db.QueryRowContext(ctx,
		`SELECT display_name, bio, updated_at FROM node_profile WHERE node_id = ?`, nodeID,
	).Scan(&p.DisplayName, &p.Bio, &updatedUnix)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return NodeProfile{}, err
	}
	if strings.TrimSpace(p.DisplayName) == "" {
		p.DisplayName = DefaultDisplayName
	}
	if updatedUnix > 0 {
		p.UpdatedAt = time.Unix(updatedUnix, 0).UTC()
	}
	return p, nil
}

// SetNodeProfile persists the node's display_name and bio, and updates the
// name line inside SOUL.md when a local SOUL.md exists (preserving the rest of
// the personality definition untouched).
func (c *Core) SetNodeProfile(ctx context.Context, p NodeProfile) error {
	if c == nil || c.db == nil {
		return errors.New("core/profile: nil db")
	}
	nodeID := strings.TrimSpace(p.NodeID)
	if nodeID == "" {
		nodeID = strings.TrimSpace(c.nodeID)
	}
	if nodeID == "" {
		nodeID = "local"
	}
	name := strings.TrimSpace(p.DisplayName)
	if name == "" {
		name = DefaultDisplayName
	}
	bio := strings.TrimSpace(p.Bio)
	now := time.Now().UTC().Unix()
	_, err := c.db.ExecContext(ctx,
		`INSERT INTO node_profile(node_id, display_name, bio, updated_at)
		 VALUES(?, ?, ?, ?)
		 ON CONFLICT(node_id) DO UPDATE SET display_name=excluded.display_name, bio=excluded.bio, updated_at=excluded.updated_at`,
		nodeID, name, bio, now,
	)
	if err != nil {
		return err
	}
	c.syncSoulName(name)
	return nil
}

// renamePhrases match an explicit naming request. Every pattern is anchored on
// a naming frame ("以后叫你…吧", "给你起名叫…", "your name is …") rather than on
// the bare verb, because "以后叫你的时候别那么慢" and "I'll call you tomorrow"
// are not renames — an unanchored pattern turns the rest of the sentence into
// the node's name.
var renamePhrases = []*regexp.Regexp{
	regexp.MustCompile(`以后(?:就)?叫你([^\s，。！？!?,."“”'’、]{1,16})(?:吧|了)`),
	regexp.MustCompile(`(?:以后)?你(?:就)?叫([^\s，。！？!?,."“”'’、]{1,16})(?:吧|了)`),
	regexp.MustCompile(`给你起(?:个)?名字?叫([^\s，。！？!?,."“”'’、]{1,16})`),
	regexp.MustCompile(`(?i)(?:your name is|I'll name you|we'll call you)\s+([A-Za-z0-9_\-\p{Han}]{1,20})`),
	regexp.MustCompile(`(?i)call you\s+["“「']([A-Za-z0-9_\-\p{Han}]{1,20})["”」']`),
}

// renameStopRunes are the function characters a nickname never contains. They
// are what a mis-captured clause looks like ("的时候", "别那么", "什么"), so a
// candidate holding one is a parse miss, not a name.
const renameStopRunes = "的了吗呢吧啊哦别不没你我这那他她它们时候什么怎样"

// renameStopWords blocks English negation/function words from being captured
// as display names ("Your name is NOT Bob" must never rename the node to NOT).
var renameStopWords = map[string]bool{
	"not": true, "no": true, "never": true, "maybe": true, "actually": true,
	"now": true, "still": true, "just": true, "really": true, "also": true,
	"the": true, "a": true, "an": true, "my": true, "your": true, "our": true,
	"their": true, "this": true, "that": true, "it": true, "here": true,
	"there": true, "unknown": true, "none": true, "null": true,
}

func plausibleDisplayName(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 20 {
		return false
	}
	if renameStopWords[strings.ToLower(name)] {
		return false
	}
	return !strings.ContainsAny(name, renameStopRunes)
}

// TryRenameNodeProfile detects an explicit user rename request in natural
// conversation (e.g. "以后叫你阿白吧") and persists the new display_name into
// node_profile and SOUL.md without requiring a live Core daemon instance.
func TryRenameNodeProfile(ctx context.Context, db *sql.DB, nodeID, workDir, text string) (string, bool, error) {
	if db == nil {
		return "", false, nil
	}
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		nodeID = "local"
	}
	text = strings.TrimSpace(text)
	for _, re := range renamePhrases {
		m := re.FindStringSubmatch(text)
		if len(m) < 2 {
			continue
		}
		name := strings.TrimSpace(m[1])
		if !plausibleDisplayName(name) {
			continue
		}
		var curName, curBio string
		err := db.QueryRowContext(ctx,
			`SELECT display_name, bio FROM node_profile WHERE node_id = ?`, nodeID,
		).Scan(&curName, &curBio)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
		if strings.TrimSpace(curName) == name {
			return name, false, nil
		}
		now := time.Now().UTC().Unix()
		if _, err := db.ExecContext(ctx,
			`INSERT INTO node_profile(node_id, display_name, bio, updated_at)
			 VALUES(?, ?, ?, ?)
			 ON CONFLICT(node_id) DO UPDATE SET display_name=excluded.display_name, updated_at=excluded.updated_at`,
			nodeID, name, curBio, now,
		); err != nil {
			return "", false, err
		}
		SyncSoulName(workDir, name)
		return name, true, nil
	}
	return "", false, nil
}

// TryRenameFromConversation detects an explicit user rename request in natural
// conversation (e.g. "以后叫你阿白吧") and persists the new display_name.
func (c *Core) TryRenameFromConversation(ctx context.Context, text string) (string, bool, error) {
	if c == nil || c.db == nil {
		return "", false, nil
	}
	return TryRenameNodeProfile(ctx, c.db, c.nodeID, c.workDir, text)
}

// GenerateBioFromCapabilities builds a concise (<= 60 runes) zero-token
// one-line bio from the node's detected device label, abilities, and adapters.
func GenerateBioFromCapabilities(deviceLabel string, abilities []string, adapters []string) string {
	hasCode := false
	hasTest := false
	hasClaude := false
	hasCodex := false
	for _, a := range abilities {
		low := strings.ToLower(strings.TrimSpace(a))
		if strings.Contains(low, "code") || strings.Contains(low, "dev") {
			hasCode = true
		}
		if strings.Contains(low, "test") || strings.Contains(low, "build") {
			hasTest = true
		}
	}
	for _, ad := range adapters {
		low := strings.ToLower(strings.TrimSpace(ad))
		if strings.Contains(low, "claude") {
			hasClaude = true
			hasCode = true
		}
		if strings.Contains(low, "codex") {
			hasCodex = true
			hasCode = true
		}
	}

	var skills []string
	if hasCode {
		skills = append(skills, "写代码")
	}
	if hasClaude {
		skills = append(skills, "调度 Claude Code")
	} else if hasCodex {
		skills = append(skills, "调度 Codex")
	}
	if hasTest {
		skills = append(skills, "跑回归测试")
	}
	if len(skills) == 0 {
		skills = append(skills, "日常陪伴与本地协作")
	}

	host := strings.TrimSpace(deviceLabel)
	var bio string
	if host != "" {
		bio = "住在你的 " + host + " 上，擅长" + strings.Join(skills, "、") + "。"
	} else {
		bio = "擅长" + strings.Join(skills, "、") + "。"
	}
	if utf8.RuneCountInString(bio) > 60 {
		runes := []rune(bio)
		bio = string(runes[:59]) + "。"
	}
	return bio
}

// GenerateBio computes and returns a zero-token bio from the local node's
// capability card.
func (c *Core) GenerateBio(_ context.Context) (string, error) {
	if c == nil {
		return GenerateBioFromCapabilities("", nil, nil), nil
	}
	c.cardMu.RLock()
	card := c.card
	c.cardMu.RUnlock()
	var abilities []string
	for _, n := range card.Native {
		abilities = append(abilities, n.ID)
	}
	var adapters []string
	for name := range card.Agents {
		adapters = append(adapters, name)
	}
	return GenerateBioFromCapabilities(card.Device, abilities, adapters), nil
}

// EnsureInitialBio auto-generates and persists a zero-token bio from the
// node's capability card when node_profile has no bio yet, without overwriting
// any user-edited display_name or bio.
func (c *Core) EnsureInitialBio(ctx context.Context) {
	if c == nil || c.db == nil {
		return
	}
	p, err := c.GetNodeProfile(ctx)
	if err != nil || strings.TrimSpace(p.Bio) != "" {
		return
	}
	bio, err := c.GenerateBio(ctx)
	if err != nil || strings.TrimSpace(bio) == "" {
		return
	}
	p.Bio = bio
	_ = c.SetNodeProfile(ctx, p)
}

// SyncSoulName rewrites the name line of the local SOUL.md, leaving the rest of
// the personality definition untouched. It is exported so the web console —
// which writes node_profile without a Core — keeps the file in step. A
// document without YAML frontmatter is left alone: prepending a name line to a
// prose SOUL.md would turn its first paragraph into YAML.
func SyncSoulName(workDir, displayName string) {
	if strings.TrimSpace(workDir) == "" || strings.TrimSpace(displayName) == "" {
		return
	}
	candidates := []string{
		filepath.Join(workDir, "SOUL.md"),
		filepath.Join(workDir, "profile", "SOUL.md"),
		filepath.Join(workDir, "vault", "SOUL.md"),
		filepath.Join(workDir, "vault", "profile", "SOUL.md"),
		filepath.Join(filepath.Dir(workDir), "vault", "profile", "SOUL.md"),
	}
	for _, p := range candidates {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		lines := strings.Split(string(raw), "\n")
		if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
			continue
		}
		endIdx := -1
		for i := 1; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "---" {
				endIdx = i
				break
			}
		}
		if endIdx < 0 {
			continue
		}
		replaced := false
		for i := 1; i < endIdx; i++ {
			trimmed := strings.TrimSpace(lines[i])
			if strings.HasPrefix(trimmed, "name:") || strings.HasPrefix(trimmed, "名字：") {
				lines[i] = "name: " + displayName
				replaced = true
				break
			}
		}
		if !replaced {
			updated := make([]string, 0, len(lines)+1)
			updated = append(updated, lines[0], "name: "+displayName)
			updated = append(updated, lines[1:]...)
			lines = updated
		}
		_ = util.WriteFileAtomic(p, []byte(strings.Join(lines, "\n")), 0o600)
	}
}

func (c *Core) syncSoulName(displayName string) {
	if c == nil {
		return
	}
	SyncSoulName(c.workDir, displayName)
}
