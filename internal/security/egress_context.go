// SPDX-License-Identifier: AGPL-3.0-or-later

package security

import (
	"context"
	"net"
	"net/url"
	"strings"
)

// EgressSource identifies where an outbound model call's content came from.
// Kind is the policy key used by source_privacy_tiers and source-scoped
// egress_pauses (for example "chat", "imap_readonly", "tsync").
type EgressSource struct {
	Kind        string
	ID          string
	Sensitivity Sensitivity
}

// SourceAliases folds the names that describe the same origin onto one policy
// key. The foreground conversation is called "conversation" by the entry
// client hook and "chat" by the egress-context doc/comments; without this a
// user who pauses one would still see calls under the other.
var SourceAliases = map[string]string{
	"conversation": "chat",
}

// CanonicalSource maps a source label to the policy key it must be paused or
// tiered under.
func CanonicalSource(kind string) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	if c, ok := SourceAliases[k]; ok {
		return c
	}
	return k
}

type egressSourceKey struct{}

// WithEgressSource attaches the source identity to ctx for every model call
// made downstream. Callers that already attached a source keep it; a nested
// call with a more specific source replaces it explicitly.
func WithEgressSource(ctx context.Context, s EgressSource) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, egressSourceKey{}, s)
}

// EgressSourceFrom returns the attached source or the zero value.
func EgressSourceFrom(ctx context.Context) EgressSource {
	if ctx == nil {
		return EgressSource{}
	}
	if v, ok := ctx.Value(egressSourceKey{}).(EgressSource); ok {
		return v
	}
	return EgressSource{}
}

// WithEgressSourceIfAbsent attaches s only when the context has no source yet.
func WithEgressSourceIfAbsent(ctx context.Context, s EgressSource) context.Context {
	if EgressSourceFrom(ctx).Kind != "" {
		return ctx
	}
	return WithEgressSource(ctx, s)
}

// IsLocalModelURL reports whether baseURL points at this machine (loopback).
// It is the same rule used by the model probe and EffectiveBaseURL diagnostics:
// hostname must be localhost, 127.0.0.1 or ::1. An empty or unparseable URL is
// treated as remote so the gate fails closed.
func IsLocalModelURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	switch host {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	// Private-network endpoints (RFC1918, ULA, link-local) are treated as local
	// too: a LAN or Tailscale Ollama must not be refused by a local_only source
	// just because it is not on the same host.
	switch {
	case host == "panda-tailscale", strings.HasSuffix(host, ".panda-tailscale.ts.net"):
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || isCGNAT(ip)
	}
	switch {
	case strings.HasSuffix(host, ".local"), strings.HasSuffix(host, ".lan"), strings.HasSuffix(host, ".home"),
		strings.HasSuffix(host, ".ts.net"), strings.HasSuffix(host, ".internal"):
		return true
	}
	return false
}

// isCGNAT reports whether ip is in 100.64.0.0/10 (RFC 6598), the range
// Tailscale assigns to tailnet devices. A tailnet model endpoint is local.
func isCGNAT(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	return ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127
}
