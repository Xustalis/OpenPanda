// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

// GET/POST /api/onboarding — the first-run wizard's persistence surface. The
// TUI walks language → terms → approval mode → model on first launch and
// records the outcome under the `ui` config section; the web console does
// the same through this endpoint so a browser-first install lands in the
// same configured state.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/agents"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/version"
)

// onboardingState is what the wizard needs to decide whether to open and
// what to prefill.
type onboardingState struct {
	Locale        string `json:"locale"`
	TermsAccepted bool   `json:"terms_accepted"`
	// TermsVersion lets the wizard re-show the license step after a terms
	// change — MIT-era installs hold terms_accepted without a version.
	TermsVersion int `json:"terms_version"`
	// TermsVersionCurrent is the revision the binary enforces. The console
	// compares against this instead of its own copy of the number: a
	// hard-coded constant in the frontend silently drifts the moment the
	// backend bumps the revision, and the drift fails in the worst
	// direction — a stale browser believes an old consent is current and
	// never re-prompts.
	TermsVersionCurrent int `json:"terms_version_current"`
	// TermsAcceptedAt is the UTC RFC3339 timestamp of the current consent,
	// mirrored into the signed audit chain as tamper-evident evidence.
	TermsAcceptedAt string `json:"terms_accepted_at"`
	Onboarded       bool   `json:"onboarded"`
	ApprovalMode    string `json:"approval_mode"`
	// SandboxMode reports the configured subprocess sandbox mode (off/standard/strict).
	SandboxMode string `json:"sandbox_mode"`
	// AutonomyTempo reports the effective autonomous background cadence.
	AutonomyTempo string `json:"autonomy_tempo"`
	// ModelCount lets the UI expose balanced autonomy only when multiple
	// models are registered.
	ModelCount int `json:"model_count"`
	// ModelConfigured tells the wizard whether the model step can be
	// skipped without leaving chat unusable.
	ModelConfigured bool `json:"model_configured"`
}

func (h *handler) getOnboarding(w http.ResponseWriter, r *http.Request) {
	if h.cfg == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("config unavailable"))
		return
	}
	writeJSON(w, h.onboardingState())
}

func (h *handler) onboardingState() onboardingState {
	mc := h.engineModel()
	st := onboardingState{
		// OAuth (model.auth) counts as configured — api_key stays empty there.
		ModelConfigured: mc.Configured() && (mc.NoAuth || strings.TrimSpace(mc.APIKey) != "" || strings.TrimSpace(mc.Auth) != ""),
		// Always the binary's revision, even when no config is readable.
		TermsVersionCurrent: config.TermsVersionCurrent,
	}
	h.readCfg(func(c *config.Config) {
		st.Locale = c.UI.Locale
		st.TermsAccepted = c.UI.TermsAccepted
		st.TermsVersion = c.UI.TermsVersion
		st.TermsAcceptedAt = c.UI.TermsAcceptedAt
		st.Onboarded = c.UI.Onboarded
		st.ApprovalMode = c.Approval.NormalizedMode()
		if parsed, err := config.ParseSandboxMode(c.Sandbox.Mode); err == nil {
			st.SandboxMode = parsed
		} else {
			st.SandboxMode = config.SandboxModeOff
		}
		st.AutonomyTempo = string(c.Assistant.Autonomy.EffectiveTempo())
		st.ModelCount = len(c.Models)
	})
	return st
}

type onboardingAgentSummary struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
}

type onboardingContext struct {
	OS              string                   `json:"os"`
	Arch            string                   `json:"arch"`
	ModelName       string                   `json:"model_name"`
	ModelCount      int                      `json:"model_count"`
	InstalledAgents []onboardingAgentSummary `json:"installed_agents"`
	ApprovalMode    string                   `json:"approval_mode"`
	SandboxMode     string                   `json:"sandbox_mode"`
	AutonomyTempo   string                   `json:"autonomy_tempo"`
}

func (h *handler) buildOnboardingContext() onboardingContext {
	osLabel := runtime.GOOS
	switch runtime.GOOS {
	case "darwin":
		osLabel = "macOS"
	case "linux":
		osLabel = "Linux"
	case "windows":
		osLabel = "Windows"
	}
	archLabel := runtime.GOARCH
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		archLabel = "Apple Silicon"
	}
	mc := h.engineModel()
	modelName := strings.TrimSpace(mc.Alias())
	if modelName == "" {
		modelName = strings.TrimSpace(mc.Model)
	}
	st := h.onboardingState()
	probed := h.agentList.get(false, func() []agentJSON {
		known := agents.Registry()
		entries := make([]agentJSON, 0, len(known))
		for _, k := range known {
			entries = append(entries, probeAgent(k))
		}
		return entries
	})
	installed := make([]onboardingAgentSummary, 0, len(probed))
	for _, a := range probed {
		if !a.Installed {
			continue
		}
		label := strings.TrimSpace(a.DisplayName)
		if label == "" {
			label = a.Name
		}
		installed = append(installed, onboardingAgentSummary{Name: a.Name, DisplayName: label})
	}
	return onboardingContext{
		OS:              osLabel,
		Arch:            archLabel,
		ModelName:       modelName,
		ModelCount:      st.ModelCount,
		InstalledAgents: installed,
		ApprovalMode:    st.ApprovalMode,
		SandboxMode:     st.SandboxMode,
		AutonomyTempo:   st.AutonomyTempo,
	}
}

func (h *handler) getOnboardingContext(w http.ResponseWriter, r *http.Request) {
	if h.cfg == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("config unavailable"))
		return
	}
	writeJSON(w, h.buildOnboardingContext())
}

type onboardingRequest struct {
	Locale        *string `json:"locale,omitempty"`
	TermsAccepted *bool   `json:"terms_accepted,omitempty"`
	Onboarded     *bool   `json:"onboarded,omitempty"`
	ApprovalMode  *string `json:"approval_mode,omitempty"`
	SandboxMode   *string `json:"sandbox_mode,omitempty"`
	AutonomyTempo *string `json:"autonomy_tempo,omitempty"`
}

func (h *handler) postOnboarding(w http.ResponseWriter, r *http.Request) {
	if h.cfg == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("config unavailable"))
		return
	}
	var req onboardingRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if req.Locale != nil {
		loc := strings.TrimSpace(*req.Locale)
		switch loc {
		case "", "en", "zh-CN", "ja", "es", "de":
		default:
			writeErr(w, http.StatusBadRequest, errors.New("unsupported locale"))
			return
		}
		if err := h.mutateCfgErr(func(c *config.Config) error {
			if h.configPath != "" {
				if err := config.UpdateSectionField(h.configPath, []string{"ui"}, "locale", loc); err != nil {
					return err
				}
			}
			c.UI.Locale = loc
			return nil
		}); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	if req.TermsAccepted != nil {
		var accepted bool
		var ts, who string
		if err := h.mutateCfgErr(func(c *config.Config) error {
			if h.configPath != "" {
				if err := config.UpdateSectionFieldBool(h.configPath, []string{"ui"}, "terms_accepted", *req.TermsAccepted); err != nil {
					return err
				}
				// Accepting stamps the current terms revision so a later
				// license change can distinguish stale consent.
				if *req.TermsAccepted {
					if err := config.UpdateSectionFieldInt(h.configPath, []string{"ui"}, "terms_version", config.TermsVersionCurrent); err != nil {
						return err
					}
					ts = time.Now().UTC().Format(time.RFC3339)
					if err := config.UpdateSectionField(h.configPath, []string{"ui"}, "terms_accepted_at", ts); err != nil {
						return err
					}
				}
			}
			c.UI.TermsAccepted = *req.TermsAccepted
			if *req.TermsAccepted {
				c.UI.TermsVersion = config.TermsVersionCurrent
				if ts == "" {
					// In-memory config path (no configPath): still stamp.
					ts = time.Now().UTC().Format(time.RFC3339)
				}
				c.UI.TermsAcceptedAt = ts
				accepted = true
				who = "local"
				if strings.TrimSpace(c.Node.Name) != "" {
					who = c.Node.Name
				}
			}
			return nil
		}); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		if accepted {
			h.recordTermsAudit(who)
		}
	}
	if req.ApprovalMode != nil {
		mode := strings.TrimSpace(*req.ApprovalMode)
		switch mode {
		case config.ApprovalModeAlways, config.ApprovalModeOnRequest, config.ApprovalModeNever:
		default:
			writeErr(w, http.StatusBadRequest, errors.New("approval_mode must be always, on-request, or never"))
			return
		}
		if err := h.mutateCfgErr(func(c *config.Config) error {
			if h.configPath != "" {
				if err := config.UpdateSectionField(h.configPath, []string{"approval"}, "mode", mode); err != nil {
					return err
				}
			}
			c.Approval.Mode = mode
			return nil
		}); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	if req.SandboxMode != nil {
		parsed, err := config.ParseSandboxMode(strings.TrimSpace(*req.SandboxMode))
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := h.mutateCfgErr(func(c *config.Config) error {
			if h.configPath != "" {
				if err := config.UpdateSectionField(h.configPath, []string{"sandbox"}, "mode", parsed); err != nil {
					return err
				}
			}
			c.Sandbox.Mode = parsed
			return nil
		}); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	if req.AutonomyTempo != nil {
		tempo := strings.ToLower(strings.TrimSpace(*req.AutonomyTempo))
		switch config.Tempo(tempo) {
		case config.TempoOff, config.TempoLight, config.TempoBalanced:
		default:
			writeErr(w, http.StatusBadRequest, errors.New("autonomy_tempo must be off, light, or balanced"))
			return
		}
		h.autonomyMu.Lock()
		err := h.mutateCfgErr(func(c *config.Config) error {
			updated := c.Assistant.Autonomy
			updated.Tempo = config.Tempo(tempo)
			updated.LegacyEnabled = false
			if len(c.Models) <= 1 && updated.Tempo == config.TempoBalanced {
				updated.Tempo = config.TempoLight
			}
			updated.NormalizeForModels(c.Models)
			if h.configPath != "" {
				if err := config.UpdateAutonomySection(h.configPath, updated); err != nil {
					return err
				}
			}
			c.Assistant.Autonomy = updated
			return nil
		})
		h.autonomyMu.Unlock()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	if req.Onboarded != nil {
		if err := h.mutateCfgErr(func(c *config.Config) error {
			if h.configPath != "" {
				if err := config.UpdateSectionFieldBool(h.configPath, []string{"ui"}, "onboarded", *req.Onboarded); err != nil {
					return err
				}
			}
			c.UI.Onboarded = *req.Onboarded
			return nil
		}); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	writeJSON(w, h.onboardingState())
}

// recordTermsAudit appends the consent to the signed audit chain so the
// acceptance is provable later (`panda audit verify`, GET /api/audit) even
// if config.yaml is edited afterwards. Best effort: without an open store
// the config timestamp remains the only record.
func (h *handler) recordTermsAudit(who string) {
	if h.db == nil {
		return
	}
	_ = core.NewSignedAudit(h.db).Record(context.Background(), security.Entry{
		Who:    who,
		What:   "terms:accept",
		Target: fmt.Sprintf("terms_version:%d", config.TermsVersionCurrent),
		Result: "ok",
		Detail: "via=web build=" + version.Version,
	})
}
