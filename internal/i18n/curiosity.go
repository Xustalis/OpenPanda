// SPDX-License-Identifier: AGPL-3.0-or-later

package i18n

func init() {
	for loc, label := range map[Locale]string{
		ChineseSimp: "看到一条与你的兴趣相关的线索，还没核实。\n{observation}",
		Japanese:    "興味のありそうな情報を見つけました。まだ未確認です。\n{observation}",
		German:      "Ein Hinweis zu deinen Interessen, den ich noch nicht überprüft habe.\n{observation}",
		Spanish:     "Encontré una pista relacionada con tus intereses. Aún no la he verificado.\n{observation}",
		English:     "I found a lead related to your interests. I haven’t verified it yet.\n{observation}",
	} {
		messages[loc]["curiosity.unverified"] = label
	}
}
