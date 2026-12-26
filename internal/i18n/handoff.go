// SPDX-License-Identifier: AGPL-3.0-or-later

package i18n

func init() {
	for loc, words := range map[Locale][3]string{
		ChineseSimp: {"任务已暂停。暂时找不到可安全接手的已授权设备，请检查设备连接、员工权限和待处理操作。", "任务已暂停。本机有尚未核实的文件改动，已保留在工作区，未发送到其他设备。", "任务已暂停。上一次操作的结果尚未确认，未在其他设备重复执行。"},
		English:     {"Paused. No safe transfer is available. Check device connectivity, employee permissions and pending work.", "Paused. Unverified changes are still in the local workspace. No files were transferred.", "Paused. The previous operation has an unknown outcome. It was not repeated on another device."},
		Japanese:    {"一時停止しました。端末の接続、権限、保留中の操作をご確認ください。", "一時停止しました。未確認の変更はローカルに保持し、転送していません。", "前の操作の結果が不明なため、別の端末では再実行せず一時停止しました。"},
		German:      {"Pausiert. Bitte Geräteverbindung, Berechtigungen und offene Vorgänge prüfen.", "Pausiert. Ungeprüfte Änderungen bleiben lokal und wurden nicht übertragen.", "Pausiert. Das Ergebnis ist unklar. Der Vorgang wurde auf keinem anderen Gerät wiederholt."},
		Spanish:     {"En pausa. Comprueba la conexión del dispositivo, los permisos y las operaciones pendientes.", "En pausa. Los cambios sin verificar se conservan en el equipo local y no se transfirieron.", "En pausa. Se desconoce el resultado de la operación anterior. No se repitió en otro dispositivo."},
	} {
		for i, k := range []string{"deviceBlocked", "deviceChanges", "devicePending"} {
			messages[loc]["handoff."+k] = words[i]
		}
	}
}
