// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/commander"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/google/uuid"
)

// BroadcastPeerNote forwards a single-hop PeerNote over the engine's live mesh
// scheduler when attached. When running standalone without connected peers, it
// returns (0, nil) after local persistence.
func (e *Engine) BroadcastPeerNote(ctx context.Context, note bus.PeerNote, targetPeerID string) (int, error) {
	if e == nil {
		return 0, nil
	}
	if sched := e.sched.Load(); sched != nil {
		return sched.BroadcastPeerNote(ctx, note, targetPeerID)
	}
	return 0, nil
}

// BroadcastPeerGroupEvent forwards one direct group event over the engine's
// live mesh scheduler. A standalone engine has no peer edge and reports zero
// recipients; the panel persists the local event separately for later catch-up.
func (e *Engine) BroadcastPeerGroupEvent(ctx context.Context, event bus.PeerGroupEvent, targetPeerID string) (int, error) {
	if e == nil {
		return 0, nil
	}
	if sched := e.sched.Load(); sched != nil {
		return sched.BroadcastPeerGroupEvent(ctx, event, targetPeerID)
	}
	return 0, nil
}

// registerLivingPartnerTools wires the v0.2.0 Living Partner & Peer Society
// conversational tools into askengine:
//  1. mutate_bundle      — single-transaction causal bundle reschedule/cancel + 24h Soft-Undo
//  2. schedule_decompose — decompose text or image schedules into human_block + agent_block causal bundles
//  3. partner_manage     — partner identity card, ephemeral memory retirement, and consent-first persuasion
func (e *Engine) registerLivingPartnerTools(reg *entry.Registry) {
	if reg == nil || e == nil {
		return
	}

	reg.Register(entry.Tool{
		Name:        "mutate_bundle",
		Description: "Inspect, reschedule, cancel, or 24h soft-undo a causal schedule bundle (`bundle_id`) in a single atomic transaction. Rescheduling checks for calendar conflicts (Ripple Check); cancelling withdraws active events/reminders/pending preps while preserving completed knowledge_artifact documents; undo restores the latest (or specified) 24-hour undo snapshot with a compensating audit event.",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action":        map[string]any{"type": "string", "enum": []string{"list", "reschedule", "cancel", "undo"}},
				"bundle_id":     map[string]any{"type": "string", "description": "Target causal bundle_id (required for reschedule/cancel; optional filter for undo)"},
				"event_id":      map[string]any{"type": "string", "description": "For reschedule only. Move just this human event when the user explicitly requests it."},
				"delta_seconds": map[string]any{"type": "integer", "description": "Relative shift in seconds for action=reschedule (e.g. 3600 for +1h, 86400 for +1d, -1800 for -30m)"},
				"undo_id":       map[string]any{"type": "string", "description": "Optional undo_id for action=undo; when omitted, restores the most recent non-expired bundle mutation"},
			},
			"required": []string{"action"},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			return e.runMutateBundleTool(ctx, args)
		},
	})

	reg.Register(entry.Tool{
		Name:        "schedule_decompose",
		Description: "Decompose a natural-language schedule text, checklist, or local schedule screenshot into linked `human_block` (with pre-departure prep) and `agent_block` calendar_events bound to one causal `bundle_id` and `owner_peer_id`, with immediate conflict detection.",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"text":          map[string]any{"type": "string", "description": "Natural-language schedule text or multi-line checklist"},
				"image_path":    map[string]any{"type": "string", "description": "Optional workspace-confined schedule screenshot image path when decomposing from an image"},
				"visibility":    map[string]any{"type": "string", "enum": []string{"personal_circle", "private"}, "description": "Use private when any part of this schedule must remain on this device."},
				"bundle_id":     map[string]any{"type": "string", "description": "Optional explicit bundle_id; auto-generated when omitted"},
				"owner_peer_id": map[string]any{"type": "string", "description": "Optional responsible mesh node_id for delivery deduplication; defaults to this device"},
			},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			return e.runScheduleDecomposeTool(ctx, args)
		},
	})

	reg.Register(entry.Tool{
		Name:        "partner_manage",
		Description: "Manage Living Partner state in conversation: read/update this Panda's personalized identity card (`profile_get` / `profile_set`: display_name + one-line bio), list or close out ended temporary `ephemeral` memories (`ephemeral_list` / `ephemeral_retire` via delete or archive to archived_history), and run the consent-first persuasion flow for `private` matters (`persuade_propose` generates a deterministically redacted preview without sending; only the operator can review and send in the console Peer Circle).",
		Tier:        defense.TierReversible,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type": "string",
					"enum": []string{
						"profile_get", "profile_set",
						"ephemeral_list", "ephemeral_retire",
						"persuade_propose",
					},
				},
				"display_name": map[string]any{"type": "string", "description": "Partner display name (for profile_set)"},
				"bio":          map[string]any{"type": "string", "description": "Partner one-line bio (for profile_set)"},
				"entry_id":     map[string]any{"type": "string", "description": "Memory entry_id (for ephemeral_retire or persuade_propose)"},
				"disposition":  map[string]any{"type": "string", "enum": []string{"delete", "archive"}, "description": "How to close out an ended ephemeral memory: 'archive' keeps medical/historical record queryable by ID without active reminders; 'delete' removes completely"},
				"peer_id":      map[string]any{"type": "string", "description": "Target mesh peer node_id (for persuade_propose)"},
				"peer_name":    map[string]any{"type": "string", "description": "Target mesh peer friendly name (for persuade_propose)"},
			},
			"required": []string{"action"},
		},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			return e.runPartnerManageTool(ctx, args)
		},
	})
}

func (e *Engine) runMutateBundleTool(ctx context.Context, args map[string]any) (string, error) {
	if e == nil || e.db == nil {
		return "", errors.New("mutate_bundle: database unavailable")
	}
	if askTaintedFromContext(ctx) {
		return "", errors.New("mutate_bundle: refused on tainted turn")
	}
	action := strings.ToLower(strings.TrimSpace(strArg(args, "action")))
	bs := proactive.NewBundleStore(e.db).
		WithVault(memory.NewVault(e.vaultDir())).
		WithRippleCheck(proactive.BuildWeatherRippleChecker(e.webHTTPClient, ""))

	switch action {
	case "list":
		now := time.Now().UTC()
		events, err := proactive.NewCalendarStore(e.db).ListRange(ctx, now.Add(-24*time.Hour), now.Add(14*24*time.Hour))
		if err != nil {
			return "", err
		}
		type undoToken struct {
			UndoID    string `json:"undo_id"`
			BundleID  string `json:"bundle_id"`
			CreatedAt int64  `json:"created_at"`
			ExpiresAt int64  `json:"expires_at"`
		}
		var undos []undoToken
		if rows, qerr := e.db.QueryContext(ctx,
			`SELECT undo_id, bundle_id, created_at, expires_at FROM bundle_undo_log WHERE expires_at > ? ORDER BY created_at DESC, rowid DESC LIMIT 10`,
			now.Unix(),
		); qerr == nil {
			for rows.Next() {
				var u undoToken
				if rows.Scan(&u.UndoID, &u.BundleID, &u.CreatedAt, &u.ExpiresAt) == nil {
					undos = append(undos, u)
				}
			}
			_ = rows.Close()
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "events": events, "undo_tokens": undos})
		return string(b), nil

	case "reschedule":
		bundleID := strArg(args, "bundle_id")
		delta := int64(intArg(args, "delta_seconds"))
		if delta == 0 {
			return "", errors.New("mutate_bundle reschedule: non-zero delta_seconds is required")
		}
		rec, err := bs.Mutate(ctx, bundleID, proactive.BundleReschedule, map[string]any{"delta_seconds": delta, "event_id": strArg(args, "event_id")})
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(map[string]any{"ok": len(rec.Conflicts) == 0, "receipt": rec})
		return string(b), nil

	case "cancel":
		bundleID := strArg(args, "bundle_id")
		rec, err := bs.Mutate(ctx, bundleID, proactive.BundleCancel, nil)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "receipt": rec})
		return string(b), nil

	case "undo":
		undoID := strArg(args, "undo_id")
		bundleFilter := strArg(args, "bundle_id")
		if undoID == "" {
			nowUnix := time.Now().UTC().Unix()
			var err error
			if bundleFilter != "" {
				err = e.db.QueryRowContext(ctx,
					`SELECT undo_id FROM bundle_undo_log WHERE bundle_id = ? AND expires_at > ? ORDER BY created_at DESC, rowid DESC LIMIT 1`,
					bundleFilter, nowUnix,
				).Scan(&undoID)
			} else {
				err = e.db.QueryRowContext(ctx,
					`SELECT undo_id FROM bundle_undo_log WHERE expires_at > ? ORDER BY created_at DESC, rowid DESC LIMIT 1`,
					nowUnix,
				).Scan(&undoID)
			}
			if errors.Is(err, sql.ErrNoRows) || undoID == "" {
				return "", errors.New("mutate_bundle undo: no active 24h undo snapshot found")
			}
			if err != nil {
				return "", err
			}
		}
		rec, err := bs.Undo(ctx, undoID)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "receipt": rec})
		return string(b), nil

	default:
		return "", fmt.Errorf("mutate_bundle: unknown action %q", action)
	}
}

func (e *Engine) runScheduleDecomposeTool(ctx context.Context, args map[string]any) (string, error) {
	if e == nil || e.db == nil {
		return "", errors.New("schedule_decompose: database unavailable")
	}
	if askTaintedFromContext(ctx) {
		return "", errors.New("schedule_decompose: refused on tainted turn")
	}
	text := strArg(args, "text")
	imgPath := strArg(args, "image_path")
	if text == "" && imgPath == "" {
		return "", errors.New("schedule_decompose: provide text or image_path")
	}

	now := time.Now()
	var parsed []proactive.CalendarEvent
	var err error
	if text != "" {
		parsed, err = proactive.ParseScheduleText(text, now)
		if err != nil {
			comp := e.lightCompleter
			if comp == nil {
				if cl := e.client.Load(); cl != nil {
					comp = cl
				}
			}
			if comp != nil {
				if llmParsed, lerr := proactive.ParseScheduleTextWithLLM(ctx, text, now, comp); lerr == nil && len(llmParsed) > 0 {
					parsed, err = llmParsed, nil
				}
			}
		}
		if err != nil {
			return "", err
		}
	} else {
		resolved, rerr := e.resolveConfinedLocalPath(imgPath)
		if rerr != nil {
			return "", rerr
		}
		const maxScheduleImageBytes = 10 << 20
		f, oerr := os.Open(resolved)
		if oerr != nil {
			return "", oerr
		}
		fi, serr := f.Stat()
		if serr != nil {
			_ = f.Close()
			return "", serr
		}
		if fi.IsDir() {
			_ = f.Close()
			return "", errors.New("image path is a directory")
		}
		if fi.Size() > maxScheduleImageBytes {
			_ = f.Close()
			return "", fmt.Errorf("image exceeds maximum size (%d bytes)", maxScheduleImageBytes)
		}
		imgBytes, ierr := io.ReadAll(io.LimitReader(f, maxScheduleImageBytes+1))
		_ = f.Close()
		if ierr != nil {
			return "", ierr
		}
		if len(imgBytes) > maxScheduleImageBytes {
			return "", fmt.Errorf("image exceeds maximum size (%d bytes)", maxScheduleImageBytes)
		}
		rec, recErr := e.scheduleImageRecognizer()
		if recErr != nil {
			return "", recErr
		}
		if e.cfg != nil {
			mr := proactive.NewModelRouter(e.db, e.cfg.Assistant.Autonomy, nil, nil, time.Now)
			if berr := mr.CheckMultimodalBudget(ctx, 1500); berr != nil {
				return "", berr
			}
		}
		parsed, err = proactive.ParseScheduleImage(ctx, imgBytes, now, rec)
		if e.cfg != nil {
			mr := proactive.NewModelRouter(e.db, e.cfg.Assistant.Autonomy, nil, nil, time.Now)
			// Unredacted screenshots are treated conservatively as S1.
			mr.RecordMultimodalUsage(security.WithEgressSourceIfAbsent(ctx, security.EgressSource{Kind: "chat", ID: "schedule_image"}), "multimodal", "schedule_image", 1500, security.SensitivityS1, false)
		}
		if err != nil {
			return "", err
		}
	}

	bundleID := strArg(args, "bundle_id")
	if bundleID == "" {
		bundleID = "bnd-" + uuid.NewString()
	}
	owner := strArg(args, "owner_peer_id")
	if owner == "" {
		owner = e.localRuntimeNodeID()
	}
	cs := proactive.NewCalendarStore(e.db)
	switch strArg(args, "visibility") {
	case "private":
		owner = e.localRuntimeNodeID()
	case "", "personal_circle":
		cs.WithOrigin(e.localRuntimeNodeID())
	default:
		return "", errors.New("schedule_decompose: unknown visibility")
	}
	saved, conflicts, err := cs.SaveSchedule(ctx, parsed, bundleID, owner)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(map[string]any{
		"ok":        true,
		"bundle_id": bundleID,
		"events":    saved,
		"conflicts": conflicts,
	})
	return string(b), nil
}

func (e *Engine) scheduleImageRecognizer() (proactive.ImageScheduleRecognizer, error) {
	if e != nil && e.scheduleRecognizer != nil {
		return e.scheduleRecognizer, nil
	}
	if e != nil && e.cfg != nil {
		if mc, ok := resolveMultimodalModelConfig(e.cfg); ok {
			return multimodalVisionRecognizer{cfg: mc, httpClient: e.webHTTPClient}, nil
		}
	}
	return nil, errors.New("schedule_decompose: no multimodal vision model configured")
}

func resolveMultimodalModelConfig(cfg *config.Config) (config.ModelConfig, bool) {
	if cfg == nil {
		return config.ModelConfig{}, false
	}
	if pool, ok := cfg.Assistant.Autonomy.ModelPools["multimodal"]; ok && len(pool.Members) > 0 {
		avail := make([]string, 0, len(cfg.Models))
		byName := make(map[string]config.ModelConfig, len(cfg.Models))
		for _, m := range cfg.Models {
			n := strings.TrimSpace(m.Name)
			if n == "" {
				n = strings.TrimSpace(m.Model)
			}
			if n != "" {
				avail = append(avail, n)
				byName[n] = m
			}
		}
		if picked, ok := pool.PickWithCapabilities(avail, []string{"vision"}, nil); ok {
			if mc, exists := byName[picked]; exists {
				return mc, true
			}
		}
		if picked, ok := pool.Pick(avail, nil); ok {
			if mc, exists := byName[picked]; exists {
				return mc, true
			}
		}
	}
	if strings.TrimSpace(cfg.Model.Model) != "" && (strings.TrimSpace(cfg.Model.APIKey) != "" || cfg.Model.NoAuth) {
		return cfg.Model, true
	}
	return config.ModelConfig{}, false
}

type multimodalVisionRecognizer struct {
	cfg        config.ModelConfig
	httpClient *http.Client
}

func (v multimodalVisionRecognizer) RecognizeSchedule(ctx context.Context, img []byte) (string, error) {
	baseURL := strings.TrimRight(commander.EffectiveBaseURL(v.cfg), "/")
	if baseURL == "" {
		return "", errors.New("multimodal recognizer: empty model endpoint")
	}
	mime := "image/png"
	if len(img) >= 3 && img[0] == 0xff && img[1] == 0xd8 && img[2] == 0xff {
		mime = "image/jpeg"
	} else if len(img) >= 12 && string(img[:4]) == "RIFF" && string(img[8:12]) == "WEBP" {
		mime = "image/webp"
	}
	dataURI := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(img)
	payload, err := json.Marshal(map[string]any{
		"model": v.cfg.Model,
		"messages": []map[string]any{
			{
				"role": "user",
				"content": []map[string]any{
					{"type": "text", "text": "请把这张日程表里的每一条日程按「HH:MM 事项名称」逐行提取出来，不要添加额外解释。"},
					{"type": "image_url", "image_url": map[string]any{"url": dataURI}},
				},
			},
		},
	})
	if err != nil {
		return "", err
	}
	endpoint := openAIChatCompletionsURL(baseURL)
	if err := security.CheckModelEndpoint(endpoint, v.cfg.AllowPlaintext); err != nil {
		return "", fmt.Errorf("multimodal recognizer endpoint blocked: %w", err)
	}
	if security.ProxyTargetMetadata(endpoint) {
		return "", errors.New("multimodal recognizer: metadata endpoint blocked")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if key := strings.TrimSpace(v.cfg.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	cl := guardedMultimodalHTTPClient(v.httpClient, v.cfg.AllowPlaintext)
	resp, err := cl.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("multimodal recognizer HTTP %d: %s", resp.StatusCode, security.Redact(truncateString(strings.TrimSpace(string(raw)), 512)))
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed.Choices) == 0 {
		return "", errors.New("multimodal recognizer: invalid completion response")
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), nil
}

func (e *Engine) runPartnerManageTool(ctx context.Context, args map[string]any) (string, error) {
	if e == nil || e.db == nil {
		return "", errors.New("partner_manage: database unavailable")
	}
	action := strings.ToLower(strings.TrimSpace(strArg(args, "action")))
	nodeID := e.localRuntimeNodeID()

	switch action {
	case "profile_get":
		name := core.DefaultDisplayName
		bio := ""
		_ = e.db.QueryRowContext(ctx,
			`SELECT display_name, bio FROM node_profile WHERE node_id = ?`, nodeID,
		).Scan(&name, &bio)
		if strings.TrimSpace(name) == "" {
			name = core.DefaultDisplayName
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "node_id": nodeID, "display_name": name, "bio": bio})
		return string(b), nil

	case "profile_set":
		if askTaintedFromContext(ctx) {
			return "", errors.New("partner_manage profile_set: refused on tainted turn")
		}
		curName := core.DefaultDisplayName
		curBio := ""
		_ = e.db.QueryRowContext(ctx,
			`SELECT display_name, bio FROM node_profile WHERE node_id = ?`, nodeID,
		).Scan(&curName, &curBio)
		if v := sanitizePartnerIdentityField(strArg(args, "display_name"), 64); v != "" {
			curName = v
		}
		if strings.TrimSpace(curName) == "" {
			curName = core.DefaultDisplayName
		}
		if _, hasBio := args["bio"]; hasBio {
			curBio = sanitizePartnerIdentityField(strArg(args, "bio"), 240)
		}
		now := time.Now().UTC().Unix()
		if _, err := e.db.ExecContext(ctx,
			`INSERT INTO node_profile(node_id, display_name, bio, updated_at)
			 VALUES(?, ?, ?, ?)
			 ON CONFLICT(node_id) DO UPDATE SET display_name=excluded.display_name, bio=excluded.bio, updated_at=excluded.updated_at`,
			nodeID, curName, curBio, now,
		); err != nil {
			return "", err
		}
		if e.cfg != nil {
			core.SyncSoulName(strings.TrimSpace(e.cfg.Storage.WorkPath), curName)
		}
		if vdir := e.vaultDir(); vdir != "" {
			core.SyncSoulName(vdir, curName)
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "node_id": nodeID, "display_name": curName, "bio": curBio})
		return string(b), nil

	case "ephemeral_list":
		lt := e.longTermStore()
		all, err := lt.ListEntries(ctx, memory.EntryFilter{
			Status:     memory.EntryStatusActive,
			Visibility: []memory.Visibility{memory.VisibilityPrivate, memory.VisibilityPersonalCircle, memory.VisibilityShared},
			Limit:      50,
		})
		if err != nil {
			return "", err
		}
		var eph []memory.Entry
		for _, item := range all {
			if item.Lifecycle == memory.LifecycleEphemeral {
				eph = append(eph, item)
			}
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "ephemeral": eph})
		return string(b), nil

	case "ephemeral_retire":
		if askTaintedFromContext(ctx) {
			return "", errors.New("partner_manage ephemeral_retire: refused on tainted turn")
		}
		entryID := strArg(args, "entry_id")
		disp := strArg(args, "disposition")
		if disp == "" {
			disp = "archive"
		}
		if err := e.longTermStore().RetireEphemeralWithVault(ctx, memory.NewVault(e.vaultDir()), entryID, disp); err != nil {
			return "", err
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "entry_id": entryID, "disposition": disp})
		return string(b), nil

	case "persuade_propose":
		if askTaintedFromContext(ctx) {
			return "", errors.New("partner_manage persuade_propose: refused on tainted turn")
		}
		entryID := strArg(args, "entry_id")
		peerID := strArg(args, "peer_id")
		peerName := strArg(args, "peer_name")
		if entryID == "" || peerID == "" {
			return "", errors.New("partner_manage persuade_propose: entry_id and peer_id are required")
		}
		prop, err := proactive.NewPersuader(e.db, nil).Propose(ctx, entryID, peerID, peerName)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "proposal": map[string]string{"persuasion_id": prop.PersuasionID, "peer_id": prop.PeerID}, "sent": false, "review_required": true})
		return string(b), nil
	default:
		return "", fmt.Errorf("partner_manage: unknown action %q", action)
	}
}

func strArg(args map[string]any, key string) string {
	if v, ok := args[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// sanitizePartnerIdentityField strips control chars, newlines, and angle
// brackets so user-set display names/bios cannot inject or spoof XML prompt
// tags such as </partner_identity>.
func sanitizePartnerIdentityField(s string, maxRunes int) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if r < 0x20 || r == 0x7f || r == '<' || r == '>' {
			continue
		}
		b.WriteRune(r)
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	runes := []rune(out)
	if maxRunes > 0 && len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return out
}
