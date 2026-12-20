// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"strings"

	"github.com/Xustalis/OpenPanda/internal/config"
)

// registeredModelView is one registry row for the model role selectors.
type registeredModelView struct {
	ID       string `json:"id"`
	Alias    string `json:"alias"`
	Name     string `json:"name,omitempty"`
	Model    string `json:"model"`
	Provider string `json:"provider,omitempty"`
	Local    bool   `json:"local"`
	Active   bool   `json:"active"`
}

func registeredModelsView(models []config.ModelConfig, active config.ModelConfig) []registeredModelView {
	out := make([]registeredModelView, 0, len(models))
	for _, m := range models {
		id := strings.TrimSpace(m.Alias())
		if id == "" {
			id = strings.TrimSpace(m.Model)
		}
		if id == "" {
			continue
		}
		out = append(out, registeredModelView{
			ID:       id,
			Alias:    m.Alias(),
			Name:     strings.TrimSpace(m.Name),
			Model:    strings.TrimSpace(m.Model),
			Provider: m.Provider,
			Local:    config.IsLocalModel(m),
			Active:   sameEntry(m, active),
		})
	}
	return out
}

func activeModelID(active config.ModelConfig) string {
	if id := strings.TrimSpace(active.Alias()); id != "" {
		return id
	}
	return strings.TrimSpace(active.Model)
}
