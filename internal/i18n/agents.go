// SPDX-License-Identifier: AGPL-3.0-or-later

package i18n

func init() {
	for loc, words := range map[Locale][3]string{
		ChineseSimp: {"用 npm 安装 {name}，不提升权限，是否继续？[y/N] ", "已取消安装。", "已安装，正在检查 {name} 的运行状态。"},
		Japanese:    {"管理者権限なしで npm から {name} をインストールしますか？ [y/N] ", "インストールをキャンセルしました。", "インストール完了。{name} の状態を確認しています。"},
		Spanish:     {"¿Instalar {name} con npm sin elevar privilegios? [y/N] ", "Instalación cancelada.", "Instalación completa. Comprobando {name}."},
		German:      {"{name} mit npm ohne erhöhte Rechte installieren? [y/N] ", "Installation abgebrochen.", "Installation abgeschlossen. Prüfe {name}."},
	} {
		for i, key := range []string{"confirm", "cancelled", "done"} {
			messages[loc]["cli.agents.install."+key] = words[i]
		}
	}
	messages[English]["cli.agents.install.confirm"] = "Install {name} with npm without elevated privileges? [y/N] "
	messages[English]["cli.agents.install.cancelled"] = "Install cancelled."
	messages[English]["cli.agents.install.done"] = "Install finished. Rechecking CLI availability and runtime readiness with `panda agents test {name}`."
}
