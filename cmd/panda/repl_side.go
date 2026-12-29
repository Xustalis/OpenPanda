// SPDX-License-Identifier: AGPL-3.0-or-later

package main

// The side channel's classic-REPL entry. The full multi-turn channel lives in
// the full-screen front end (cmd/panda/tui_side.go), which has a second
// composer to put it beside. The line-oriented loop still honours `/btw
// <question>` (and `/side <question>`) as a one-shot ask whose transcript is
// isolated from the main thread: it reads the thread as reference, never
// appends the question or answer to it, and prints the answer here.

import (
	"strings"

	"github.com/Xustalis/OpenPanda/internal/i18n"
)

// cmdSide answers /side and /btw in the line-oriented REPL.
func (r *repl) cmdSide(arg string) {
	question := strings.TrimSpace(arg)
	if question == "" {
		r.outln(i18n.T(r.loc, "repl.side.usage"))
		return
	}
	r.askTurn(question, "", true)
}
