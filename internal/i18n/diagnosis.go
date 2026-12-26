// SPDX-License-Identifier: AGPL-3.0-or-later
package i18n

func init() {
	for loc, words := range map[Locale][6]string{
		English:     {"Unknown agent", "CLI missing from PATH. Open Team to install.", "CLI found. Live connection untested.", "Last run succeeded.", "The headless provider has no registered adapter. Select a supported provider in the dsh headless profile, then retry.", "Last run failed. Check the execution trace."},
		ChineseSimp: {"未知员工", "在 PATH 中未找到命令，可在团队页安装。", "已检测到命令，尚未实时验证连接。", "上次执行成功。", "上次启动时，该服务商没有可用适配器。请检查 dsh 的 headless 配置，将默认服务商改为已支持的选项后重试。", "上次执行失败，可查看执行记录。"},
		Japanese:    {"不明なエージェント", "PATH にありません。チームでインストールできます。", "CLI を検出しました。接続は未検証です。", "前回は成功しました。", "プロバイダーのアダプターがありません。dsh の headless 設定を確認してください。", "前回は失敗しました。実行履歴を確認してください。"},
		Spanish:     {"Agente desconocido", "CLI ausente. Instálala desde Equipo.", "CLI detectada. Conexión sin verificar.", "La última ejecución tuvo éxito.", "Falta el adaptador. Selecciona un proveedor compatible en el perfil headless de dsh.", "La última ejecución falló. Revisa el registro."},
		German:      {"Unbekannter Agent", "CLI fehlt. Unter Team installieren.", "CLI gefunden. Verbindung ungeprüft.", "Letzter Lauf erfolgreich.", "Adapter fehlt. Unterstützten Anbieter im headless-Profil von dsh auswählen.", "Letzter Lauf fehlgeschlagen. Protokoll prüfen."},
	} {
		for i, key := range []string{"unknown", "missing", "installed", "success", "adapter", "failed"} {
			messages[loc]["diagnose."+key] = words[i]
		}
	}
}
