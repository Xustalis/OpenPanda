// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"
	"fmt"
	"strings"
)

// Privacy tiers and pause scopes as the console-facing API validates them.
// The literals are duplicated from internal/security/egress_policy.go, which
// owns the database rows; neither package may import the other, and
// webui/panel has a cross-package test that fails if the two sets drift.
const (
	PrivacyTierStandard  = "standard"
	PrivacyTierStrict    = "strict"
	PrivacyTierLocalOnly = "local_only"
)

const (
	PauseScopeSource      = "source"
	PauseScopeProvider    = "provider"
	PauseScopeGlobal      = "global"
	PauseScopeGlobalValue = "*"
)

// ValidPrivacyTier reports whether tier names a tier the store accepts.
// The empty tier is the default (standard), not an error — a blank value
// means one thing everywhere, the same rule the exposure mode follows.
func ValidPrivacyTier(tier string) bool {
	t := normalizeTier(tier)
	if t == "" {
		return true
	}
	switch t {
	case PrivacyTierStandard, PrivacyTierStrict, PrivacyTierLocalOnly:
		return true
	default:
		return false
	}
}

// NormalizePrivacyTier trims and lowercases a tier, falling back to standard
// for anything unrecognized so a caller never stores a junk value by accident.
func NormalizePrivacyTier(tier string) string {
	switch t := normalizeTier(tier); t {
	case PrivacyTierStrict, PrivacyTierLocalOnly:
		return t
	default:
		return PrivacyTierStandard
	}
}

func normalizeTier(tier string) string {
	return strings.ToLower(strings.TrimSpace(tier))
}

// NormalizePauseScope validates one pause request and returns the canonical
// (kind, value) pair. A global pause always stores the wildcard value; every
// other scope requires a non-empty value.
func NormalizePauseScope(kind, value string) (string, string, error) {
	k := strings.ToLower(strings.TrimSpace(kind))
	v := strings.TrimSpace(value)
	switch k {
	case PauseScopeGlobal:
		return PauseScopeGlobal, PauseScopeGlobalValue, nil
	case PauseScopeSource, PauseScopeProvider:
		if v == "" {
			return "", "", fmt.Errorf("config: pause scope %s requires a value", k)
		}
		return k, v, nil
	default:
		return "", "", errors.New("config: unknown pause scope " + k)
	}
}

// The "is this model local" predicate already lives in autonomy.go
// (IsLocalModel), shared with the background model router, so the privacy gate
// and the autonomy route cannot disagree about what "local" means.

// CapabilityNote is a user-visible capability note: a stable key the console
// can localize plus an English fallback rendered verbatim when it cannot.
type CapabilityNote struct {
	Key  string `json:"key"`
	Text string `json:"text"`
}

// TierCapabilityNote returns the honest capability-downgrade note for a tier.
// The standard tier has no downgrade and therefore no note.
func TierCapabilityNote(tier string) CapabilityNote {
	switch normalizeTier(tier) {
	case PrivacyTierLocalOnly:
		return CapabilityNote{
			Key:  "privacy.tier.local_only.note",
			Text: "This source is limited to local models; cloud models are refused for it, so cloud-only capabilities are unavailable.",
		}
	case PrivacyTierStrict:
		return CapabilityNote{
			Key:  "privacy.tier.strict.note",
			Text: "This source always leaves the machine with redaction applied.",
		}
	default:
		return CapabilityNote{}
	}
}
