// SPDX-License-Identifier: AGPL-3.0-or-later

package i18n

func init() {
	mergeMessages(English, associationEN)
	mergeMessages(ChineseSimp, associationZH)
	mergeMessages(Japanese, associationJA)
	mergeMessages(Spanish, associationES)
	mergeMessages(German, associationDE)
}

// The one sentence an in-turn collision appends to an answer.
var associationEN = map[string]string{
	"ask.collision.note": "(One thing that might be related: {text})",
}

var associationZH = map[string]string{
	"ask.collision.note": "（我想到一件可能相关的事：{text}）",
}

var associationJA = map[string]string{
	"ask.collision.note": "（関連しそうなことを一つ思い出しました：{text}）",
}

var associationES = map[string]string{
	"ask.collision.note": "(Se me ocurre algo que podría estar relacionado: {text})",
}

var associationDE = map[string]string{
	"ask.collision.note": "(Mir fällt etwas ein, das damit zusammenhängen könnte: {text})",
}
