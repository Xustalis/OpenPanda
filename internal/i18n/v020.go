// SPDX-License-Identifier: AGPL-3.0-or-later

package i18n

func init() {
	mergeMessages(English, v020EN)
	mergeMessages(ChineseSimp, v020ZH)
	mergeMessages(Japanese, v020JA)
	mergeMessages(Spanish, v020ES)
	mergeMessages(German, v020DE)
}

var v020EN = map[string]string{
	"cli.help.d.intent":      "unified concerns, multi-year campaigns, and opportunity matching",
	"cli.help.d.grant":       "manage user-confirmed ActionClass grants and commitments",
	"cli.help.d.brain":       "single-brain lease status, failover mode (auto/manual), and promotion",
	"cli.help.d.tray":        "lightweight zero-CGO desktop tray notifier & quick-capture helper",
	"doctor.ego.ok":          "ego-browser     detected at {path} (TaskSpace + handOff ready)",
	"doctor.ego.fallback":    "ego-browser     not installed — browser work falls back to chrome-cdp",
	"doctor.budget.ok":       "proactive budgets   active (organize {org}, work {work})",
	"doctor.budget.paused":   "proactive budgets   paused ({reason}) — foreground work protected",
	"doctor.brain.ok":        "brain lease     owner={owner} epoch={epoch} failover={mode}",
	"doctor.brain.uninit":    "brain lease     not initialized yet (acquired automatically on daemon start)",
	"doctor.memchain.ok":     "memory chain    verified OK ({count} immutable events)",
	"doctor.memchain.fail":   "memory chain    integrity error ({err})",
	"doctor.vaults.ok":       "external vaults {count} Obsidian vault mount(s) accessible",
	"doctor.vaults.fail":     "external vaults mount unreadable at {path} ({err})",
	"doctor.rss.ok":          "macro feeds     {count} RSS/Atom worldview feed(s) configured",
	"doctor.memsync.ok":      "memory sync     cross-subnet replication active ({peers} peer(s))",
	"doctor.memsync.outbox":  "memory sync     {count} offline capture(s) queued for primary flush",
	"doctor.memsync.orphans": "memory sync     {count} split-brain orphan segment(s) awaiting manual review (panda brain orphans)",
}

var v020ZH = map[string]string{
	"cli.help.d.intent":      "统一关切、跨十年长程战役与机会捕获",
	"cli.help.d.grant":       "管理用户显式确认的 ActionClass 授权与承诺账本",
	"cli.help.d.brain":       "单主脑租约状态、故障转移模式（auto/manual）与切主",
	"cli.help.d.tray":        "轻量零 CGO 桌面托盘通知与全局极速投喂助手",
	"doctor.ego.ok":          "ego-browser     已检测到 {path}（支持 TaskSpace 与 handOff）",
	"doctor.ego.fallback":    "ego-browser     未安装 — 浏览器工作面自动回退至 chrome-cdp",
	"doctor.budget.ok":       "主动预算桶      正常（整理 {org}，干活 {work}）",
	"doctor.budget.paused":   "主动预算桶      已静默暂停（{reason}）— 前台工作额度受保护",
	"doctor.brain.ok":        "主脑租约        owner={owner} epoch={epoch} failover={mode}",
	"doctor.brain.uninit":    "主脑租约        尚未初始化（守护进程启动时自动获取）",
	"doctor.memchain.ok":     "记忆哈希链      校验通过（{count} 条不可变事件）",
	"doctor.memchain.fail":   "记忆哈希链      完整性异常（{err}）",
	"doctor.vaults.ok":       "外部知识库      已挂载 {count} 个可访问的 Obsidian 笔记库",
	"doctor.vaults.fail":     "外部知识库      挂载目录不可访问：{path}（{err}）",
	"doctor.rss.ok":          "宏观视野源      已配置 {count} 个 RSS/Atom 订阅源",
	"doctor.memsync.ok":      "跨网段记忆同步  已启用（{peers} 个对端节点）",
	"doctor.memsync.outbox":  "跨网段记忆同步  {count} 条离线速记待回传主脑",
	"doctor.memsync.orphans": "跨网段记忆同步  发现 {count} 段脑裂孤儿日志待人工核对（运行 panda brain orphans 查看）",
}

var v020JA = map[string]string{
	"cli.help.d.intent":      "統一された関心事・長期キャンペーン・機会マッチング",
	"cli.help.d.grant":       "ユーザー確認済みの ActionClass 権限とコミットメント管理",
	"cli.help.d.brain":       "単一ブレインリース状態・フェイルオーバー設定(auto/manual)・昇格",
	"cli.help.d.tray":        "軽量ゼロ CGO デスクトップトレイ通知・クイックキャプチャ",
	"doctor.ego.ok":          "ego-browser     {path} を検出（TaskSpace / handOff 対応）",
	"doctor.ego.fallback":    "ego-browser     未導入 — chrome-cdp フォールバックを使用",
	"doctor.budget.ok":       "自律予算        稼働中（整理 {org}、実行 {work}）",
	"doctor.budget.paused":   "自律予算        一時停止中（{reason}）— 前景対話を保護",
	"doctor.brain.ok":        "ブレインリース  owner={owner} epoch={epoch} failover={mode}",
	"doctor.brain.uninit":    "ブレインリース  未初期化（デーモン起動時に自動取得）",
	"doctor.memchain.ok":     "記憶チェーン    検証 OK（不変イベント {count} 件）",
	"doctor.memchain.fail":   "記憶チェーン    整合性エラー（{err}）",
	"doctor.vaults.ok":       "外部Vault       Obsidian マウント {count} 件にアクセス可能",
	"doctor.vaults.fail":     "外部Vault       マウント先にアクセス不可: {path}（{err}）",
	"doctor.rss.ok":          "マクロフィード  RSS/Atom フィード {count} 件を設定済み",
	"doctor.memsync.ok":      "記憶同期        クロスサブネット複製が有効（ピア {peers} 台）",
	"doctor.memsync.outbox":  "記憶同期        オフライン記録 {count} 件がプライマリ送信待ち",
	"doctor.memsync.orphans": "記憶同期        スプリットブレイン孤立セグメント {count} 件を要確認（panda brain orphans）",
}

var v020ES = map[string]string{
	"cli.help.d.intent":      "inquietudes unificadas, campañas multianuales y detección de oportunidades",
	"cli.help.d.grant":       "gestionar permisos ActionClass confirmados por el usuario y compromisos",
	"cli.help.d.brain":       "estado del lease de cerebro único, modo failover (auto/manual) y promoción",
	"cli.help.d.tray":        "asistente ligero sin CGO de bandeja de escritorio y captura rápida",
	"doctor.ego.ok":          "ego-browser     detectado en {path} (TaskSpace y handOff listos)",
	"doctor.ego.fallback":    "ego-browser     no instalado — el navegador usa chrome-cdp como respaldo",
	"doctor.budget.ok":       "presupuestos    activos (organizar {org}, trabajo {work})",
	"doctor.budget.paused":   "presupuestos    pausados ({reason}) — primer plano protegido",
	"doctor.brain.ok":        "brain lease     owner={owner} epoch={epoch} failover={mode}",
	"doctor.brain.uninit":    "brain lease     aún sin inicializar (se adquiere al iniciar el daemon)",
	"doctor.memchain.ok":     "cadena memoria  verificada OK ({count} eventos inmutables)",
	"doctor.memchain.fail":   "cadena memoria  error de integridad ({err})",
	"doctor.vaults.ok":       "bóvedas ext.    {count} montaje(s) de Obsidian accesibles",
	"doctor.vaults.fail":     "bóvedas ext.    montaje ilegible en {path} ({err})",
	"doctor.rss.ok":          "fuentes macro   {count} feed(s) RSS/Atom configurados",
	"doctor.memsync.ok":      "sinc. memoria   replicación entre subredes activa ({peers} nodo(s))",
	"doctor.memsync.outbox":  "sinc. memoria   {count} captura(s) sin conexión esperando envío al primario",
	"doctor.memsync.orphans": "sinc. memoria   {count} segmento(s) huérfano(s) de split-brain requieren revisión (panda brain orphans)",
}

var v020DE = map[string]string{
	"cli.help.d.intent":      "vereinheitlichte Anliegen, Langzeit-Kampagnen und Chancen-Abgleich",
	"cli.help.d.grant":       "benutzerbestätigte ActionClass-Freigaben und Zusagen verwalten",
	"doctor.ego.ok":          "ego-browser     gefunden unter {path} (TaskSpace & handOff bereit)",
	"doctor.ego.fallback":    "ego-browser     nicht installiert — Fallback auf chrome-cdp aktiv",
	"doctor.budget.ok":       "Proaktiv-Budget aktiv (Ordnen {org}, Arbeit {work})",
	"doctor.budget.paused":   "Proaktiv-Budget pausiert ({reason}) — Vordergrund geschützt",
	"doctor.brain.ok":        "Brain-Lease     owner={owner} epoch={epoch} failover={mode}",
	"doctor.brain.uninit":    "Brain-Lease     noch nicht initialisiert (wird beim Daemon-Start bezogen)",
	"cli.help.d.brain":       "Single-Brain-Lease-Status, Failover-Modus (auto/manual) und Übernahme",
	"cli.help.d.tray":        "leichter Zero-CGO-Desktop-Tray-Notifier & Schnellerfassungs-Helfer",
	"doctor.memchain.ok":     "Speicherkette   verifiziert OK ({count} unveränderliche Ereignisse)",
	"doctor.memchain.fail":   "Speicherkette   Integritätsfehler ({err})",
	"doctor.vaults.ok":       "Externe Vaults  {count} Obsidian-Vault-Mount(s) erreichbar",
	"doctor.vaults.fail":     "Externe Vaults  Mount nicht lesbar unter {path} ({err})",
	"doctor.rss.ok":          "Makro-Feeds     {count} RSS/Atom-Feeds konfiguriert",
	"doctor.memsync.ok":      "Speicher-Sync   Subnetz-übergreifende Replikation aktiv ({peers} Peer(s))",
	"doctor.memsync.outbox":  "Speicher-Sync   {count} Offline-Notiz(en) warten auf Übertragung an den Primary",
	"doctor.memsync.orphans": "Speicher-Sync   {count} Split-Brain-Waisensegment(e) zur manuellen Prüfung (panda brain orphans)",
}
