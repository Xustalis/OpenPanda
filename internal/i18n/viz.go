// SPDX-License-Identifier: AGPL-3.0-or-later

package i18n

func init() {
	entries := map[string]map[Locale]string{
		"tui.viz.peersRunning": {
			English:     "{n} running",
			ChineseSimp: "{n} 运行中",
			Japanese:    "{n} 実行中",
			Spanish:     "{n} activos",
			German:      "{n} aktiv",
		},
		"tui.viz.peersReview": {
			English:     "{n} needs you",
			ChineseSimp: "{n} 待你确认",
			Japanese:    "{n} 要確認",
			Spanish:     "{n} te necesita",
			German:      "{n} Freigabe",
		},
		"tui.viz.peersPrefix": {
			English:     "Together",
			ChineseSimp: "协作中",
			Japanese:    "連携中",
			Spanish:     "En equipo",
			German:      "Zusammen",
		},
		"tui.viz.progress": {
			English:     "Progress",
			ChineseSimp: "进度",
			Japanese:    "進捗",
			Spanish:     "Progreso",
			German:      "Fortschritt",
		},
		"tui.sidebar.summaryRun": {
			English:     "{n} live",
			ChineseSimp: "{n} 运行",
			Japanese:    "{n} 実行",
			Spanish:     "{n} act.",
			German:      "{n} aktiv",
		},
		"tui.sidebar.summaryReview": {
			English:     "{n} ok?",
			ChineseSimp: "{n} 待审",
			Japanese:    "{n} 確認",
			Spanish:     "{n} rev.",
			German:      "{n} offen",
		},
		"tui.sidebar.summaryDone": {
			English:     "{n} done",
			ChineseSimp: "{n} 完成",
			Japanese:    "{n} 完了",
			Spanish:     "{n} ok",
			German:      "{n} fertig",
		},
	}
	for key, byLoc := range entries {
		for loc, text := range byLoc {
			messages[loc][key] = text
		}
	}
}
