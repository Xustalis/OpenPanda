// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Visibility governs whether a memory record may leave the local device.
// private is hard-locked at both SQLite and outbound transport layers;
// personal_circle may sync with same-owner mesh peers; shared flows only
// within participating group/task peers.
type Visibility string

const (
	VisibilityPrivate        Visibility = "private"
	VisibilityPersonalCircle Visibility = "personal_circle"
	VisibilityShared         Visibility = "shared"
)

// Lifecycle distinguishes durable long-term facts from time-bounded ephemeral
// states that are rechecked and retired.
const (
	LifecycleDurable   = "durable"
	LifecycleEphemeral = "ephemeral"
)

// ErrPrivateLeak is returned when a private record reaches any outbound
// replication, social sync, or export assertion boundary.
var ErrPrivateLeak = errors.New("memory: private entry reached an outbound channel")

// ValidVisibility reports whether v is one of the three closed visibility tiers.
func ValidVisibility(v Visibility) bool {
	switch v {
	case VisibilityPrivate, VisibilityPersonalCircle, VisibilityShared:
		return true
	default:
		return false
	}
}

// NormalizeVisibility returns v if valid, or VisibilityPersonalCircle when empty.
func NormalizeVisibility(v Visibility) Visibility {
	v = Visibility(strings.ToLower(strings.TrimSpace(string(v))))
	if ValidVisibility(v) {
		return v
	}
	return VisibilityPersonalCircle
}

// VisibilityFromShareable maps legacy shareable booleans onto the default
// personal_circle tier: visibility is now the sole authority for cross-node
// sharing, while shareable only governs sub-agent delegation.
func VisibilityFromShareable(_ bool) Visibility {
	return VisibilityPersonalCircle
}

// Entry is one line of a curated Vault file (design
// docs/design/v0.2.0/memory-and-autonomy-redesign.md, "条目格式"). The file is the
// authority; this struct is what the SQLite index stores for it.
type Entry struct {
	EntryID string
	File    string
	LineNo  int

	Subject  string
	Category string
	AttrKey  string
	Content  string
	Status   string

	ObservedAt   int64
	SupersededBy string
	Importance   int

	Triggers    []string
	ProjectKeys []string
	SourceIDs   []string

	OriginClass string
	SessionKind string

	ContentSHA256 string
	Confidence    float64
	Shareable     bool
	ValidFrom     int64
	ValidTo       int64
	Asserted      bool

	RecallCount    int
	LastRecalledAt int64
	UpdatedAt      int64

	Visibility   Visibility
	Lifecycle    string
	RecheckAt    int64
	SourcePeerID string
	BundleID     string
}

// EntryStatusActive, EntryStatusSuperseded, and EntryStatusArchivedHistory are
// the statuses a curated entry may carry. Superseded and archived_history rows
// stay inspectable by ID without ranking in default active queries.
const (
	EntryStatusActive          = "active"
	EntryStatusSuperseded      = "superseded"
	EntryStatusArchivedHistory = "archived_history"
)

// ValidSubject reports whether s names one of the four memory subjects:
// user, self, world, or project:<non-empty id>.
func ValidSubject(s string) bool {
	switch s {
	case "user", "self", "world":
		return true
	}
	return strings.HasPrefix(s, "project:") && len(s) > len("project:")
}

// HasEntryLines reports whether a curated file body carries at least one
// annotated entry line. A file that does not is still free-form prose.
func HasEntryLines(content string) bool {
	for _, line := range strings.Split(content, "\n") {
		if _, ok := ParseEntryLine(line); ok {
			return true
		}
	}
	return false
}

// annotationKeys are the only keys ParseEntryLine reads; anything else in the
// comment is ignored so a hand-written note never breaks the index.
var annotationKeys = map[string]bool{
	"subject": true, "category": true, "key": true, "status": true,
	"observed": true, "importance": true, "trigger": true, "source": true,
	"project": true, "visibility": true, "lifecycle": true, "bundle": true,
	"recheck_at": true, "shareable": true, "asserted": true, "origin": true, "source_peer": true,
}

// ParseEntryLine parses one curated entry line. The content is everything
// before the first HTML comment; annotations are `key:value` pairs inside the
// comments, where a value may contain spaces (a new annotation starts at the
// next `key:` token). A line without a valid subject annotation is rejected so
// unannotated markdown bullets never masquerade as curated entries.
func ParseEntryLine(line string) (Entry, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "- ") {
		return Entry{}, false
	}
	body := trimmed[2:]
	content := body
	if idx := strings.Index(body, "<!--"); idx >= 0 {
		content = body[:idx]
	}
	content = strings.TrimSpace(content)
	if content == "" {
		return Entry{}, false
	}
	e := Entry{Content: content, Status: EntryStatusActive}
	for _, comment := range htmlComments(body) {
		applyAnnotations(&e, comment)
	}
	if !ValidSubject(e.Subject) {
		return Entry{}, false
	}
	if e.Importance < 0 || e.Importance > 10 {
		return Entry{}, false
	}
	return e, true
}

// htmlComments returns the text of every complete HTML comment in s.
func htmlComments(s string) []string {
	var out []string
	for {
		start := strings.Index(s, "<!--")
		if start < 0 {
			return out
		}
		s = s[start+len("<!--"):]
		end := strings.Index(s, "-->")
		if end < 0 {
			return out
		}
		out = append(out, s[:end])
		s = s[end+len("-->"):]
	}
}

// applyAnnotations reads `key:value` pairs from one comment body. A value
// runs until the next token that starts a known annotation key, so trigger
// phrases such as "make gate" survive.
func applyAnnotations(e *Entry, comment string) {
	var current string
	var value []string
	flush := func() {
		if current == "" {
			return
		}
		joined := strings.TrimSpace(strings.Join(value, " "))
		switch current {
		case "subject":
			e.Subject = joined
		case "category":
			e.Category = joined
		case "key":
			e.AttrKey = joined
		case "status":
			if joined != "" {
				e.Status = joined
			}
		case "observed":
			if t, err := time.Parse("2006-01-02", joined); err == nil {
				e.ObservedAt = t.UTC().Unix()
			}
		case "importance":
			if n, err := strconv.Atoi(joined); err == nil {
				e.Importance = n
			}
		case "trigger":
			e.Triggers = splitList(joined, ",")
		case "source":
			e.SourceIDs = splitList(joined, ",")
		case "project":
			e.ProjectKeys = splitList(joined, ";")
		case "visibility":
			if v := Visibility(strings.ToLower(joined)); ValidVisibility(v) {
				e.Visibility = v
			}
		case "lifecycle":
			if joined == LifecycleDurable || joined == LifecycleEphemeral {
				e.Lifecycle = joined
			}
		case "bundle":
			e.BundleID = joined
		case "recheck_at":
			if ts, err := strconv.ParseInt(joined, 10, 64); err == nil && ts >= 0 {
				e.RecheckAt = ts
			} else if t, err := time.Parse(time.RFC3339, joined); err == nil {
				e.RecheckAt = t.UTC().Unix()
			}
		case "shareable":
			e.Shareable = joined == "true" || joined == "1"
		case "asserted":
			e.Asserted = joined == "true" || joined == "1"
		case "origin":
			if ValidOrigin(OriginClass(joined)) {
				e.OriginClass = joined
			}
		case "source_peer":
			e.SourcePeerID = joined
		}
	}
	for _, tok := range strings.Fields(comment) {
		name, rest, found := strings.Cut(tok, ":")
		if found && annotationKeys[name] {
			flush()
			current, value = name, []string{rest}
			continue
		}
		if current != "" {
			value = append(value, tok)
		}
	}
	flush()
}

func splitList(s, sep string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, sep)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// FormatEntryLine renders an entry as one curated line. Empty fields are
// omitted; subject, key and status are always written so a later parse and a
// hand edit agree on what the line is.
// ValidateEntryLineText rejects multi-line text or HTML comment delimiters
// that would break single-line curated Vault annotation parsing and bypass
// line-scoped visibility:private replication filters.
func ValidateEntryLineText(content string) error {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return errors.New("memory: content is required")
	}
	if strings.ContainsAny(trimmed, "\r\n") {
		return errors.New("memory: curated entry must be a single line")
	}
	if strings.Contains(trimmed, "<!--") || strings.Contains(trimmed, "-->") {
		return errors.New("memory: curated entry must not contain HTML comment markers")
	}
	return nil
}

func stripHTMLCommentMarkers(s string) string {
	for strings.Contains(s, "<!--") || strings.Contains(s, "-->") {
		s = strings.ReplaceAll(s, "<!--", "")
		s = strings.ReplaceAll(s, "-->", "")
	}
	return s
}

func sanitizeEntryLineContent(content string) string {
	s := stripHTMLCommentMarkers(content)
	s = strings.Join(strings.Fields(s), " ")
	s = stripHTMLCommentMarkers(s)
	return strings.TrimSpace(s)
}

// sanitizeAnnotationToken strips CR/LF, HTML comment markers, and all embedded
// whitespace so a metadata field can never inject another annotation key (such
// as origin:owner) or a second entry line.
func sanitizeAnnotationToken(v string) string {
	s := stripHTMLCommentMarkers(v)
	s = strings.Join(strings.Fields(s), "")
	return stripHTMLCommentMarkers(s)
}

func sanitizeAnnotationList(items []string, sep string) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		s := sanitizeAnnotationToken(it)
		if sep != "" {
			s = strings.ReplaceAll(s, sep, "")
		}
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// sanitizeTriggerList preserves multi-word trigger phrases (e.g. "make gate")
// while stripping newlines, HTML comment markers, commas, and any token that
// begins with a known annotation key (`key:`) so triggers cannot spoof metadata.
func sanitizeTriggerList(items []string) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		s := stripHTMLCommentMarkers(it)
		s = strings.ReplaceAll(s, ",", " ")
		toks := strings.Fields(s)
		clean := make([]string, 0, len(toks))
		for _, tok := range toks {
			tok = stripHTMLCommentMarkers(tok)
			if name, _, found := strings.Cut(tok, ":"); found && annotationKeys[name] {
				continue
			}
			if tok != "" {
				clean = append(clean, tok)
			}
		}
		if len(clean) > 0 {
			out = append(out, strings.Join(clean, " "))
		}
	}
	return out
}

func FormatEntryLine(e Entry) string {
	var b strings.Builder
	b.WriteString("- ")
	b.WriteString(sanitizeEntryLineContent(e.Content))
	b.WriteString(" <!--")
	b.WriteString(" subject:" + sanitizeAnnotationToken(e.Subject))
	if cat := sanitizeAnnotationToken(e.Category); cat != "" {
		b.WriteString(" category:" + cat)
	}
	b.WriteString(" key:" + sanitizeAnnotationToken(e.AttrKey))
	status := sanitizeAnnotationToken(e.Status)
	if status == "" {
		status = EntryStatusActive
	}
	b.WriteString(" status:" + status)
	if e.ObservedAt > 0 {
		b.WriteString(" observed:" + time.Unix(e.ObservedAt, 0).UTC().Format("2006-01-02"))
	}
	if e.Importance > 0 {
		b.WriteString(fmt.Sprintf(" importance:%d", e.Importance))
	}
	if triggers := sanitizeTriggerList(e.Triggers); len(triggers) > 0 {
		b.WriteString(" trigger:" + strings.Join(triggers, ","))
	}
	if sources := sanitizeAnnotationList(e.SourceIDs, ","); len(sources) > 0 {
		b.WriteString(" source:" + strings.Join(sources, ","))
	}
	if projects := sanitizeAnnotationList(e.ProjectKeys, ";"); len(projects) > 0 {
		b.WriteString(" project:" + strings.Join(projects, ";"))
	}
	if e.Visibility == VisibilityPrivate || e.Visibility == VisibilityShared {
		b.WriteString(" visibility:" + string(e.Visibility))
	}
	if e.Lifecycle == LifecycleEphemeral {
		b.WriteString(" lifecycle:" + e.Lifecycle)
	}
	if e.RecheckAt > 0 {
		b.WriteString(fmt.Sprintf(" recheck_at:%d", e.RecheckAt))
	}
	if bid := sanitizeAnnotationToken(e.BundleID); bid != "" {
		b.WriteString(" bundle:" + bid)
	}
	if e.Shareable {
		b.WriteString(" shareable:true")
	}
	if e.Asserted {
		b.WriteString(" asserted:true")
	}
	if e.OriginClass != "" && e.OriginClass != string(OriginAgent) && ValidOrigin(OriginClass(e.OriginClass)) {
		b.WriteString(" origin:" + e.OriginClass)
	}
	if sp := sanitizeAnnotationToken(e.SourcePeerID); sp != "" {
		b.WriteString(" source_peer:" + sp)
	}
	b.WriteString(" -->")
	return b.String()
}
