// SPDX-License-Identifier: AGPL-3.0-or-later

package intake

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestWebWatcherRejectsBadSchemePrivateAndNon2xx(t *testing.T) {
	ctx := context.Background()
	w := NewWebWatcher(nil)
	if _, _, err := w.Poll(ctx, "file:///etc/passwd", "local"); err == nil {
		t.Fatal("expected file:// scheme rejected")
	}
	if _, _, err := w.Poll(ctx, "http://169.254.169.254/latest/meta-data", "meta"); err == nil {
		t.Fatal("expected metadata host rejected")
	}

	custom := NewWebWatcher(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader("<html>not found</html>")),
				Header:     make(http.Header),
			}, nil
		}),
	})
	if _, changed, err := custom.Poll(ctx, "https://example.org/page", "p"); err == nil || changed {
		t.Fatalf("expected 404 error without hashing as change, got changed=%v err=%v", changed, err)
	}
}

func TestIMAPFolderEscapingDateAndFoldedHeaders(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	if _, err := readIMAPHeadersOverConnFolder(clientConn, "u", "p", "INBOX\r\nDELETE", 5, now); err == nil {
		t.Fatal("expected CRLF folder rejected")
	}

	var gotLogin, gotExamine string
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
				gotLogin = cmd
				_, _ = fmt.Fprintf(serverConn, "%s OK logged in\r\n", tag)
			case strings.HasPrefix(cmd, "EXAMINE"):
				gotExamine = cmd
				_, _ = fmt.Fprintf(serverConn, "%s OK [READ-ONLY] examined\r\n", tag)
			case strings.HasPrefix(cmd, "UID SEARCH"):
				_, _ = fmt.Fprintf(serverConn, "* SEARCH 7\r\n%s OK done\r\n", tag)
			case strings.HasPrefix(cmd, "UID FETCH"):
				_, _ = fmt.Fprintf(serverConn, "* 7 FETCH (BODY[HEADER.FIELDS (FROM SUBJECT DATE)] {120}\r\nFrom: boss@example.org\r\nSubject: Line One\r\n Line Two\r\nDate: Fri, 18 Dec 2026 09:30:00 +0000\r\n\r\n)\r\n%s OK done\r\n", tag)
			case strings.HasPrefix(cmd, "LOGOUT"):
				_, _ = fmt.Fprintf(serverConn, "* BYE\r\n%s OK bye\r\n", tag)
				return
			}
		}
	}()

	sigs, err := readIMAPHeadersOverConnFolder(clientConn, `alice`, `p"a\ss`, "Archive/2026", 5, now)
	if err != nil {
		t.Fatalf("readIMAPHeadersOverConnFolder: %v", err)
	}
	if !strings.Contains(gotLogin, `"p\"a\\ss"`) {
		t.Fatalf("unexpected RFC 3501 LOGIN escaping: %q", gotLogin)
	}
	if gotExamine != `EXAMINE "Archive/2026"` {
		t.Fatalf("unexpected EXAMINE folder: %q", gotExamine)
	}
	if len(sigs) != 1 || sigs[0].Title != "Line One Line Two" {
		t.Fatalf("expected unfolded subject, got %+v", sigs)
	}
	if !strings.Contains(sigs[0].Snippet, "Date: Fri, 18 Dec 2026 09:30:00 +0000") || sigs[0].ObservedAt.Year() != 2026 || sigs[0].ObservedAt.Day() != 18 {
		t.Fatalf("expected DATE parsed and kept, got %+v", sigs[0])
	}
}
