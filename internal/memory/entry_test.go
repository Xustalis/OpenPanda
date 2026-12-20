// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"reflect"
	"testing"
	"time"
)

func TestParseEntryLineFull(t *testing.T) {
	line := `- Always answer in Chinese; keep technical terms in English. <!-- subject:user category:preference key:user.style.language status:active observed:2026-12-12 importance:8 trigger:语言,回答,language source:ev-7f3a,card-3b project:demo;other -->`
	e, ok := ParseEntryLine(line)
	if !ok {
		t.Fatalf("ParseEntryLine(%q) = _, false", line)
	}
	if e.Subject != "user" || e.Category != "preference" || e.AttrKey != "user.style.language" {
		t.Errorf("subject/category/key = %q/%q/%q", e.Subject, e.Category, e.AttrKey)
	}
	if e.Content != "Always answer in Chinese; keep technical terms in English." {
		t.Errorf("content = %q", e.Content)
	}
	if e.Status != "active" {
		t.Errorf("status = %q", e.Status)
	}
	want := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC).Unix()
	if e.ObservedAt != want {
		t.Errorf("observed_at = %d, want %d", e.ObservedAt, want)
	}
	if e.Importance != 8 {
		t.Errorf("importance = %d", e.Importance)
	}
	if !reflect.DeepEqual(e.Triggers, []string{"语言", "回答", "language"}) {
		t.Errorf("triggers = %#v", e.Triggers)
	}
	if !reflect.DeepEqual(e.SourceIDs, []string{"ev-7f3a", "card-3b"}) {
		t.Errorf("source_ids = %#v", e.SourceIDs)
	}
	if !reflect.DeepEqual(e.ProjectKeys, []string{"demo", "other"}) {
		t.Errorf("project_keys = %#v", e.ProjectKeys)
	}
}

func TestParseEntryLineNeutralDefaults(t *testing.T) {
	if _, ok := ParseEntryLine("  - 修 CI 前先跑 make gate。"); ok {
		t.Fatal("ParseEntryLine must reject an entry without a valid subject annotation")
	}
	if _, ok := ParseEntryLine("  - 修 CI 前先跑 make gate。 <!-- subject: -->"); ok {
		t.Fatal("ParseEntryLine must reject an entry with an empty subject annotation")
	}
	e, ok := ParseEntryLine("  - 修 CI 前先跑 make gate。 <!-- subject:user -->")
	if !ok {
		t.Fatal("ParseEntryLine returned false for a valid minimal entry")
	}
	if e.Importance != 0 || e.Status != "active" || e.Triggers != nil || e.SourceIDs != nil {
		t.Errorf("minimal entry is not neutral: %+v", e)
	}
	if e.Subject != "user" || e.AttrKey != "" {
		t.Errorf("minimal entry subject/key = %q %q", e.Subject, e.AttrKey)
	}
}

func TestParseEntryLineRejectsUnknownSubject(t *testing.T) {
	if _, ok := ParseEntryLine("- x <!-- subject:team key:a.b -->"); ok {
		t.Error("ParseEntryLine accepted an unknown subject")
	}
	if _, ok := ParseEntryLine("not an entry line"); ok {
		t.Error("ParseEntryLine accepted a line that is not an entry")
	}
	if _, ok := ParseEntryLine("- x <!-- subject:project: key:a.b -->"); ok {
		t.Error("ParseEntryLine accepted an empty project id")
	}
}

func TestParseEntryLineKeepsCJKTriggers(t *testing.T) {
	e, ok := ParseEntryLine("- 报名提醒 <!-- subject:user key:user.remind.contest trigger:比赛,报名 -->")
	if !ok {
		t.Fatal("ParseEntryLine returned false")
	}
	if !reflect.DeepEqual(e.Triggers, []string{"比赛", "报名"}) {
		t.Errorf("triggers = %#v", e.Triggers)
	}
}

func TestParseEntryLineTriggerWithSpaces(t *testing.T) {
	e, ok := ParseEntryLine("- 修 CI <!-- subject:self key:self.work.ci_fix trigger:CI,make gate source:ev-1 -->")
	if !ok {
		t.Fatal("ParseEntryLine returned false")
	}
	if !reflect.DeepEqual(e.Triggers, []string{"CI", "make gate"}) {
		t.Errorf("triggers = %#v", e.Triggers)
	}
	if !reflect.DeepEqual(e.SourceIDs, []string{"ev-1"}) {
		t.Errorf("source_ids = %#v", e.SourceIDs)
	}
}

func TestFormatEntryLineRoundTrip(t *testing.T) {
	in := Entry{
		Subject:     "self",
		Category:    "work",
		AttrKey:     "self.work.ci_fix",
		Content:     "修 CI 前先跑 make gate，再动依赖。",
		Status:      "active",
		ObservedAt:  time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC).Unix(),
		Importance:  9,
		Triggers:    []string{"CI", "make gate"},
		SourceIDs:   []string{"ev-91c2", "card-3b"},
		ProjectKeys: []string{"demo"},
	}
	out, ok := ParseEntryLine(FormatEntryLine(in))
	if !ok {
		t.Fatalf("round trip failed to parse: %q", FormatEntryLine(in))
	}
	in.EntryID, in.File, in.LineNo = "", "", 0
	in.ContentSHA256, in.RecallCount, in.LastRecalledAt, in.UpdatedAt = "", 0, 0, 0
	in.OriginClass, in.SessionKind = "", ""
	in.Confidence, in.Shareable, in.ValidFrom, in.ValidTo, in.Asserted = 0, false, 0, 0, false
	if !reflect.DeepEqual(out, in) {
		t.Errorf("round trip mismatch:\n got %+v\nwant %+v\nline %q", out, in, FormatEntryLine(in))
	}
}

func TestValidSubject(t *testing.T) {
	for _, s := range []string{"user", "self", "world", "project:demo"} {
		if !ValidSubject(s) {
			t.Errorf("ValidSubject(%q) = false", s)
		}
	}
	for _, s := range []string{"", "team", "project:", "project", "USER"} {
		if ValidSubject(s) {
			t.Errorf("ValidSubject(%q) = true", s)
		}
	}
}
