// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"fmt"
	"sort"
	"time"

	"github.com/Xustalis/OpenPanda/internal/cognition"
	"github.com/Xustalis/OpenPanda/internal/intake"
)

// ScheduleBlock is one suggested time block in today's dynamic schedule.
type ScheduleBlock struct {
	Start  string `json:"start"` // "09:00"
	End    string `json:"end"`   // "11:00"
	Kind   string `json:"kind"`  // "calendar" | "deep_work" | "social_buffer" | "campaign"
	Title  string `json:"title"`
	Source string `json:"source"`
}

// DefaultEnergyRhythm returns the standard daytime focus profile when no custom
// Cognitive Twin curve has been recorded yet.
func DefaultEnergyRhythm() cognition.EnergyRhythm {
	return cognition.EnergyRhythm{
		PeakHours:    []int{9, 10, 11, 14, 15},
		FatigueHours: []int{13, 22, 23},
		QuietStart:   23,
		QuietEnd:     8,
	}
}

// BuildDailySchedule combines today's read-only calendar events with the user's
// Cognitive Twin energy rhythm and active campaign goals, always reserving a
// social/relationship buffer block.
func BuildDailySchedule(day time.Time, events []intake.CalendarEvent, rhythm cognition.EnergyRhythm, activeCampaigns []string) []ScheduleBlock {
	busy := make(map[int]bool)
	var blocks []ScheduleBlock

	y, m, d := day.Date()
	for _, ev := range events {
		ey, em, ed := ev.Start.Date()
		if ey != y || em != m || ed != d {
			continue
		}
		h := ev.Start.Hour()
		endH := h + 1
		if !ev.End.IsZero() && ev.End.Hour() > h {
			endH = ev.End.Hour()
		}
		for hr := h; hr < endH; hr++ {
			busy[hr] = true
		}
		blocks = append(blocks, ScheduleBlock{
			Start:  fmt.Sprintf("%02d:%02d", ev.Start.Hour(), ev.Start.Minute()),
			End:    fmt.Sprintf("%02d:%02d", endH, 0),
			Kind:   "calendar",
			Title:  ev.Summary,
			Source: "calendar_ics",
		})
	}

	// Place a deep-work block on the first contiguous free peak-hour window.
	peakTitle := "深度专注工作块"
	if len(activeCampaigns) > 0 {
		peakTitle = "深度推进：" + activeCampaigns[0]
	}
	for _, hr := range rhythm.PeakHours {
		if !busy[hr] && !busy[hr+1] && hr+2 <= 22 {
			busy[hr] = true
			busy[hr+1] = true
			blocks = append(blocks, ScheduleBlock{
				Start:  fmt.Sprintf("%02d:00", hr),
				End:    fmt.Sprintf("%02d:00", hr+2),
				Kind:   "deep_work",
				Title:  peakTitle,
				Source: "cognitive_twin",
			})
			break
		}
	}

	// Reserve a 1-hour human/social buffer (anti-cold-pruning invariant).
	for _, hr := range []int{17, 18, 19, 12} {
		if !busy[hr] {
			busy[hr] = true
			blocks = append(blocks, ScheduleBlock{
				Start:  fmt.Sprintf("%02d:00", hr),
				End:    fmt.Sprintf("%02d:00", hr+1),
				Kind:   "social_buffer",
				Title:  "缓冲与人情往来时段（回复重要消息 / 休息）",
				Source: "anti_cold_pruning",
			})
			break
		}
	}

	sort.Slice(blocks, func(i, j int) bool { return blocks[i].Start < blocks[j].Start })
	return blocks
}

// BuildDailyScheduleGated runs BuildDailySchedule behind a TempoGate.
func BuildDailyScheduleGated(day time.Time, events []intake.CalendarEvent, rhythm cognition.EnergyRhythm, activeCampaigns []string, gate *TempoGate) ([]ScheduleBlock, error) {
	var blocks []ScheduleBlock
	if gate != nil {
		if err := gate.Wrap("speculative_prep", func() error {
			blocks = BuildDailySchedule(day, events, rhythm, activeCampaigns)
			return nil
		}); err != nil {
			return nil, err
		}
		return blocks, nil
	}
	return BuildDailySchedule(day, events, rhythm, activeCampaigns), nil
}
