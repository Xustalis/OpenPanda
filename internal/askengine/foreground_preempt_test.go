// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/conversation"
	"github.com/Xustalis/OpenPanda/internal/proactive"
)

func TestAskTurnsScopedPreemptsCuriosityBeforeAdmission(t *testing.T) {
	ctx, release, started := proactive.BeginCuriosity(context.Background())
	if !started {
		t.Fatal("could not start fixture curiosity run")
	}
	defer release()
	var engine Engine
	_, err := engine.AskTurnsScoped(context.Background(), nil, "foreground request", AskScope{ReplyTo: "round"}, false, StreamCallbacks{})
	if err != conversation.ErrConflict {
		t.Fatalf("AskTurnsScoped error = %v, want early conversation conflict", err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("foreground AskTurnsScoped did not cancel active curiosity")
	}
}
