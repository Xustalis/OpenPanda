// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

// A stored API key belongs to the endpoint it was saved for. Every panel path
// that can change a row's base_url while carrying the old key forward — the
// settings form, the connectivity test, reuse_from on add, and the edit form —
// goes through this check. Without it a token holder can re-point a row at
// their own host and read the credential out of the request headers.

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/providers"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// endpointHost returns the host a URL dials, for error messages. sameEndpointHost
// (models.go) decides whether two URLs share a credential's host.
func endpointHost(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// effectiveEndpointBase returns baseURL when explicit, otherwise the catalog
// provider's default base URL so copy_from / reuse_from cannot confuse an
// empty base URL with a matching host.
func effectiveEndpointBase(provider, baseURL string) string {
	if b := strings.TrimSpace(baseURL); b != "" {
		return b
	}
	if p, ok := providers.Lookup(strings.TrimSpace(provider)); ok {
		return p.BaseURL
	}
	return ""
}

var defaultPanelGuardedTransport = &http.Transport{
	Proxy:                 security.ProxyForRequest,
	DialContext:           security.GuardedDialContext(&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}),
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          32,
	MaxIdleConnsPerHost:   8,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   10 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
}

func newGuardedHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: defaultPanelGuardedTransport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("endpoint: too many redirects")
			}
			if err := checkCustomBaseURL(req.URL.String()); err != nil {
				return err
			}
			if security.ProxyTargetMetadata(req.URL.String()) {
				return errors.New("endpoint: refusing redirect to cloud metadata address")
			}
			if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				req.Header.Del("Authorization")
				req.Header.Del("x-api-key")
			}
			return nil
		},
	}
}

func truncateRunes(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
