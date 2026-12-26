// SPDX-License-Identifier: AGPL-3.0-or-later

package i18n

func init() {
	for loc, words := range map[Locale][8]string{
		ChineseSimp: {"{goal} 的准备材料", "来源", "目标", "完成标准", "原文摘录", "行动清单", "已根据「{title}」准备好草稿，请查看。", "「{title}」有新进展。草稿未能保存，请检查工作目录。"},
		English:     {"Preparation for {goal}", "Source", "Goal", "Acceptance criteria", "Source excerpt", "Action items", "A draft based on “{title}” is ready to review.", "There’s an update to “{title}”. I couldn’t save the draft. Please check the workspace."},
		Japanese:    {"「{goal}」の準備資料", "情報源", "目標", "完了条件", "原文の抜粋", "対応事項", "「{title}」に基づく下書きができました。ご確認ください。", "「{title}」に更新があります。下書きを保存できませんでした。作業フォルダをご確認ください。"},
		Spanish:     {"Preparación para {goal}", "Fuente", "Objetivo", "Criterios de aceptación", "Extracto", "Acciones", "El borrador basado en «{title}» está listo para revisar.", "Hay novedades sobre «{title}». No pude guardar el borrador. Revisa la carpeta de trabajo."},
		German:      {"Vorbereitung für {goal}", "Quelle", "Ziel", "Abnahmekriterien", "Auszug", "Nächste Schritte", "Der Entwurf zu „{title}“ liegt zur Prüfung bereit.", "Es gibt Neuigkeiten zu „{title}“. Der Entwurf konnte nicht gespeichert werden. Bitte prüfe den Arbeitsordner."},
	} {
		for i, key := range []string{"title", "source", "goal", "criteria", "excerpt", "actions", "ready", "failed"} {
			messages[loc]["prep."+key] = words[i]
		}
	}
}
