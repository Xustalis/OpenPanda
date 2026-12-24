// SPDX-License-Identifier: AGPL-3.0-or-later

package intake

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSensoryBusCalendarWorkspaceWebAndIMAP(t *testing.T) {
	now := time.Date(2026, 12, 7, 21, 0, 0, 0, time.UTC)

	// 1. ICS Calendar parser
	ics := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:evt-1\r\nSUMMARY:机器人竞赛初赛截止\r\nLOCATION:华东赛区\r\nDTSTART:20261215T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	evts := ParseICS(ics)
	if len(evts) != 1 || evts[0].Summary != "机器人竞赛初赛截止" {
		t.Fatalf("ParseICS: %+v", evts)
	}
	calSigs := CalendarEventsToSignals(evts, now)
	if len(calSigs) != 1 || !calSigs[0].Tainted {
		t.Fatalf("CalendarEventsToSignals: %+v", calSigs)
	}

	// 2. NoiseFilter (0-token keyword + dedup)
	nf := NewNoiseFilter([]string{"机器人竞赛", "红头文件"})
	if !nf.Admit(calSigs[0]) {
		t.Fatal("expected matching calendar signal admitted")
	}
	if nf.Admit(calSigs[0]) {
		t.Fatal("expected duplicate signal dropped")
	}
	if nf.Admit(SensorySignal{Source: "web_watch", Title: "促销广告", Snippet: "限时五折"}) {
		t.Fatal("expected unrelated promo dropped")
	}

	// 3. WorkspaceWatcher incremental mtime+sha256
	dir := t.TempDir()
	notePath := filepath.Join(dir, "contest.md")
	_ = os.WriteFile(notePath, []byte("# 比赛准备\n收集红头文件"), 0o600)
	ww := NewWorkspaceWatcher([]string{dir})
	s1, err := ww.Scan(now)
	if err != nil || len(s1) != 1 || !s1[0].Tainted {
		t.Fatalf("first scan: len=%d err=%v", len(s1), err)
	}
	s2, err := ww.Scan(now)
	if err != nil || len(s2) != 0 {
		t.Fatalf("unchanged second scan should emit 0, got %d err=%v", len(s2), err)
	}
	_ = os.WriteFile(notePath, []byte("# 比赛准备\n已更新报名表草稿"), 0o600)
	s3, err := ww.Scan(now.Add(time.Second))
	if err != nil || len(s3) != 1 {
		t.Fatalf("modified scan should emit 1, got %d err=%v", len(s3), err)
	}

	// 4. WebWatcher change detection
	web := NewWebWatcher(nil)
	wsig, changed := web.CheckContent("https://contest.example.org/notice", "赛区公告", "<html><body><h1>2026 华东赛区红头文件</h1></body></html>", now)
	if !changed || !wsig.Tainted || !strings.Contains(wsig.Snippet, "红头文件") {
		t.Fatalf("first web check: sig=%+v changed=%v", wsig, changed)
	}
	if _, changed2 := web.CheckContent("https://contest.example.org/notice", "赛区公告", "<html><body><h1>2026 华东赛区红头文件</h1></body></html>", now); changed2 {
		t.Fatal("unchanged web page should not re-emit")
	}

	// 5. Read-only IMAP RFC 3501 EXAMINE over in-memory net.Pipe
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	go func() {
		r := bufio.NewReader(serverConn)
		_, _ = fmt.Fprint(serverConn, "* OK IMAP ready\r\n")
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			parts := strings.SplitN(line, " ", 2)
			if len(parts) < 2 {
				continue
			}
			tag, cmd := parts[0], parts[1]
			switch {
			case strings.HasPrefix(cmd, "LOGIN"):
				_, _ = fmt.Fprintf(serverConn, "%s OK logged in\r\n", tag)
			case strings.HasPrefix(cmd, "EXAMINE"):
				_, _ = fmt.Fprintf(serverConn, "%s OK [READ-ONLY] examined\r\n", tag)
			case strings.HasPrefix(cmd, "UID SEARCH") || strings.HasPrefix(cmd, "SEARCH"):
				_, _ = fmt.Fprintf(serverConn, "* SEARCH 101\r\n%s OK search done\r\n", tag)
			case strings.HasPrefix(cmd, "UID FETCH") || strings.HasPrefix(cmd, "FETCH"):
				_, _ = fmt.Fprintf(serverConn, "* 101 FETCH (BODY[HEADER.FIELDS (FROM SUBJECT DATE)] {48}\r\nFrom: committee@contest.org\r\nSubject: Red Header Notice\r\n\r\n)\r\n%s OK fetch done\r\n", tag)
			case strings.HasPrefix(cmd, "LOGOUT"):
				_, _ = fmt.Fprintf(serverConn, "* BYE\r\n%s OK bye\r\n", tag)
				return
			}
		}
	}()
	mailSigs, err := readIMAPHeadersOverConn(clientConn, "user@example.com", "app-pass", 5, now)
	if err != nil || len(mailSigs) != 1 || mailSigs[0].Title != "Red Header Notice" || !mailSigs[0].Tainted {
		t.Fatalf("IMAP read-only failed: sigs=%+v err=%v", mailSigs, err)
	}
}
