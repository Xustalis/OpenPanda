// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"strings"

	"github.com/Xustalis/OpenPanda/internal/notify"
	"github.com/Xustalis/OpenPanda/internal/sessions"
)

// notifyProactiveTurn mirrors a Panda-initiated partner message onto the
// desktop so reaching the user never depends on a console window being open.
// The sweep lease already guarantees a single process delivers, so daemon and
// standalone `panda web` never double-notify.
func notifyProactiveTurn(sess *sessions.Session, turn sessions.Turn) {
	if turn.Urgency == "quiet" {
		return
	}
	body := strings.TrimSpace(turn.Text)
	if body == "" {
		return
	}
	title := "OpenPanda"
	if sess != nil {
		if name := strings.TrimSpace(sess.Title); name != "" {
			title = "OpenPanda · " + name
		}
	}
	if runes := []rune(body); len(runes) > 140 {
		body = string(runes[:140]) + "…"
	}
	notify.OSAsync(title, body)
}
