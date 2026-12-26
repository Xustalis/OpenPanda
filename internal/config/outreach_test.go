// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import "testing"

func TestOutreachConfigDefaultsAndValidation(t *testing.T) {
	var def OutreachConfig
	if def.EffectiveIMMinUrgency() != "gentle" {
		t.Fatalf("default im_min_urgency = %q, want gentle", def.EffectiveIMMinUrgency())
	}
	if def.AllowsIM("urgent") {
		t.Fatal("disabled IM must reject outreach")
	}
	if !def.MorningEnabled() || !def.EveningEnabled() || !def.IdleCheckInEnabled() {
		t.Fatal("briefing/review/checkin should default to enabled")
	}
	qs, qe := def.EffectiveQuietHours()
	if qs != 23 || qe != 7 {
		t.Fatalf("default quiet hours = (%d,%d), want (23,7)", qs, qe)
	}

	on := OutreachConfig{IMEnabled: true, IMMinUrgency: "urgent"}
	if !on.AllowsIM("urgent") || on.AllowsIM("gentle") || on.AllowsIM("quiet") {
		t.Fatal("urgent threshold mismatch")
	}
	all := OutreachConfig{IMEnabled: true, IMMinUrgency: "all"}
	if !all.AllowsIM("quiet") || !all.AllowsIM("gentle") || !all.AllowsIM("urgent") {
		t.Fatal("all threshold mismatch")
	}
	if err := (OutreachConfig{IMMinUrgency: "bogus"}).Validate(); err == nil {
		t.Fatal("expected invalid im_min_urgency error")
	}
	badHour := 25
	if err := (OutreachConfig{QuietStartHour: &badHour}).Validate(); err == nil {
		t.Fatal("expected invalid quiet_start_hour error")
	}
	auto := AutonomyConfig{Tempo: TempoLight, Outreach: OutreachConfig{IMMinUrgency: "bogus"}}
	if err := auto.Validate(); err == nil {
		t.Fatal("AutonomyConfig.Validate must validate Outreach")
	}
}
