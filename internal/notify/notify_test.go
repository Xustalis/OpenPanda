// SPDX-License-Identifier: AGPL-3.0-or-later

package notify

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNotifyCommandBuilders(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
	defer cancel()

	linuxCmd := linuxNotifyCmd(ctx, "/usr/bin/notify-send", "-u", "critical body")
	wantLinux := []string{"/usr/bin/notify-send", "--", "-u", "critical body"}
	if !slices.Equal(linuxCmd.Args, wantLinux) {
		t.Fatalf("linux args = %v, want %v", linuxCmd.Args, wantLinux)
	}

	darwinCmd := darwinNotifyCmd(ctx, `t"$(id)`, "body\ntext")
	if !slices.Contains(darwinCmd.Args, "--") || darwinCmd.Args[len(darwinCmd.Args)-2] != "body\ntext" || darwinCmd.Args[len(darwinCmd.Args)-1] != `t"$(id)` {
		t.Fatalf("unexpected darwin args: %v", darwinCmd.Args)
	}

	winCmd := windowsNotifyCmd(ctx, `t"$(id)`, "body")
	if strings.Contains(winCmd.Args[3], `$(id)`) {
		t.Fatalf("windows script interpolated title: %s", winCmd.Args[3])
	}
	if !slices.Contains(winCmd.Env, `OPENPANDA_NOTIFY_TITLE=t"$(id)`) || !slices.Contains(winCmd.Env, "OPENPANDA_NOTIFY_BODY=body") {
		t.Fatalf("windows env missing notification vars: %v", winCmd.Env)
	}
}

func TestOSAsyncDropsWhenSlotsFull(t *testing.T) {
	for range maxAsyncSent {
		osAsyncSem <- struct{}{}
	}
	defer func() {
		for range maxAsyncSent {
			<-osAsyncSem
		}
	}()
	// Must return immediately without spawning a blocked goroutine.
	done := make(chan struct{})
	go func() {
		OSAsync("title", "body")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("OSAsync blocked when semaphore was full")
	}
	if got := len(osAsyncSem); got != maxAsyncSent {
		t.Fatalf("semaphore len = %d, want %d", got, maxAsyncSent)
	}
}
