// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"sync"
)

var curiosityRuns = struct {
	sync.Mutex
	foreground int
	next       uint64
	cancel     context.CancelFunc
}{}

// BeginCuriosity registers the single in-process curiosity run and returns a
// child context. A foreground request cancels that context immediately. The
// release function must be called when the run exits.
func BeginCuriosity(parent context.Context) (context.Context, func(), bool) {
	curiosityRuns.Lock()
	if curiosityRuns.cancel != nil || curiosityRuns.foreground > 0 {
		curiosityRuns.Unlock()
		return parent, func() {}, false
	}
	curiosityRuns.next++
	id := curiosityRuns.next
	ctx, cancel := context.WithCancel(parent)
	curiosityRuns.cancel = cancel
	curiosityRuns.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			cancel()
			curiosityRuns.Lock()
			if curiosityRuns.next == id {
				curiosityRuns.cancel = nil
			}
			curiosityRuns.Unlock()
		})
	}
	return ctx, release, true
}

// PreemptCuriosity cancels active background curiosity work so a foreground
// ask can use the model and network lanes immediately.
func PreemptCuriosity() {
	curiosityRuns.Lock()
	cancel := curiosityRuns.cancel
	curiosityRuns.Unlock()
	if cancel != nil {
		cancel()
	}
}

// BeginForeground holds off new curiosity work until all concurrent asks exit.
func BeginForeground() func() {
	curiosityRuns.Lock()
	curiosityRuns.foreground++
	cancel := curiosityRuns.cancel
	curiosityRuns.Unlock()
	if cancel != nil {
		cancel()
	}
	return sync.OnceFunc(func() {
		curiosityRuns.Lock()
		curiosityRuns.foreground--
		curiosityRuns.Unlock()
	})
}
