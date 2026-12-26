# 🐼 OpenPanda

**もう一つの AI ではない。すべての AI を束ねる側。**

やってほしいことを伝えれば、Panda が手元の機器と既存エージェントへ作業を振り分け、承認と独立検証を通して結果を持ち帰ります。

セルフホスト · P2P 直結 · ベンダー中継なし · 約 40 MB RSS · macOS / Linux / Windows

[English](README.md) · [简体中文](README.zh-CN.md) · [日本語](README.ja.md) · [Español](README.es.md) · [Deutsch](README.de.md)

[公式サイト](https://xustalis.github.io/OpenPanda/) · [ドキュメント](docs/README.md)

[![Release](https://img.shields.io/github/v/release/Xustalis/OpenPanda?label=release&color=blue)](https://github.com/Xustalis/OpenPanda/releases)
[![License: AGPL v3](https://img.shields.io/badge/License-AGPL_v3-blue.svg)](LICENSE)
![Go](https://img.shields.io/badge/Go-%E2%89%A51.26-00ADD8)
![Python](https://img.shields.io/badge/Python-%E2%89%A53.10-3776AB)
![Platforms](https://img.shields.io/badge/プラットフォーム-macOS%20%7C%20Linux%20%7C%20Windows-lightgrey)
![Memory](https://img.shields.io/badge/常駐メモリ-~40MB%20RSS-brightgreen)
![No Cloud Relay](https://img.shields.io/badge/クラウド中継-なし-success)

---

## ▶ デモ

![OpenPanda 50 秒マルチデバイス・ワークフロー](site/media/openpanda-demo.gif)

1. **日々の詰まり** — 複数の AI ウィンドウと別々のマシンを手動で往復し、「完了」が本当にテストを通ったか自分で確認する負担。
2. **単一入口・機器横断の並列配信** — OpenPanda に複合タスクを一度伝えるだけで、計画を分解し能力に応じてオンライン機器へ並列派発。
3. **承認ゲートと独立検証** — 高リスク操作は人の承認で一時停止し、実行出力と独立検証の根拠を分けてからクローズ。

---

## ⚡ なぜ OpenPanda なのか

Claude Code、Codex、OpenCode などの端末エージェントは強力ですが、単一マシンの単一端末に閉じ、引き継ぎ結果が本当に通ったかを独立検証する仕組みを持ちません。いまのエージェントで完結するならそのままで十分です。管理する複数機器と異なるツールをまたぎ、**基準の提示 → 機器横断の実行 → 独立検証** を一つのタスクにまとめたいときに OpenPanda を加えます。

OpenPanda は「出力を返した」ことと「検証に合格した」ことを厳密に分離します。

- **不可逆操作の承認ゲート** — 可逆な処理は自律実行し、破壊的・外部影響のある操作は OS サンドボックス下で人の承認を待機。
- **未検証のまま完了しない** — 検証根拠のない実行を無言で `done` にせず、失敗時は原因を添えて再派発。
- **回線断でも崩れない** — 自前のネットワーク上で P2P 直結しベンダー中継なし。切断時はタスク状態を保持して安全に復旧。

```
┌─────────────────────────────────────────────────────────────┐
│                      あなた：1 つの指示                      │
│            (ターミナル TUI / Web コンソール / CLI)           │
└──────────────────────────────┬──────────────────────────────┘
                               │
                  ┌────────────▼────────────┐
                  │     🐼 OpenPanda        │
                  │   意図解析・最適ルーティング │
                  │   実行監督・セキュリティ制御 │
                  └────────────┬────────────┘
                               │ 直接 P2P リンク (WS + シールド UDP・中継なし)
     ┌─────────────────────────┼─────────────────────────┐
     │                         │                         │
┌────▼──────────────┐   ┌──────▼────────────┐   ┌────────▼────────────┐
│  MacBook (Worker) │   │  Linux Build Box  │   │  Raspberry Pi / SBC │
│  - Claude Code    │   │  - Codex / Docker │   │  - 24時間常駐デーモン│
└───────────────────┘   └───────────────────┘   └─────────────────────┘
```

**同梱アダプター:** Claude Code、OpenAI Codex、OpenCode、Grok Build、DeepSeek Harness、Antigravity、Hermes、Pi、ZCode、OpenClaw、および任意のヘッドレス stdin/stdout CLI 向け汎用ブリッジ。

---

## 🚀 クイックスタート

単一の静的 Go バイナリをインストール（約 40 MB RSS、外部ランタイム不要）：

```bash
# macOS / Linux
curl -fsSL https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.sh | sh

# macOS (Homebrew)
brew install Xustalis/openpanda/openpanda
```

Windows (PowerShell): `irm https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.ps1 | iex`

初期化して起動：

```bash
panda init      # ハードウェアと導入済みエージェントを自動検出
panda           # 対話型ターミナル TUI
panda web       # ローカル Web コンソールを起動
```

2 台目の機器をペアリング：

```bash
panda pair <peer-address>   # 相手側で `panda pair confirm` を実行して短縮コードを確認
```

ソースからビルド：`git clone` 後に `make build`（Go ≥ 1.26.12、CGO 不要）。インプレース更新：`panda update`。

---

## ✨ 主な機能

### オーケストレーションと独立検証
- **意図分類と永続プラン** — 雑談・管理照会・実行タスクを判別。複数段プランは承認後に実行され、目標は会話ラウンドをまたいで再開可能。
- **監督ループと受入契約** — 実際に実行されたコマンドと受入条件（`panda task add --accept`）で完了を判定し、`done` / `unverified` / `blocked` を区別。
- **マルチモデル冗長化とサーキットブレーカー** — ノード単位で複数プロバイダーを管理し、上限到達や 401/403 で自動切替。エージェント別のモデル・並列数もホットリロード対応。
- **マルチハーネス並列実行** — `panda task add --agents a,b --mode parallel` で複数エージェントへ同時実行。同一リポジトリの並列作業はパス範囲付き隔離 worktree で保護。
- **段階的承認と OS サンドボックス** — 不可逆操作を停止して承認を求め、OS サンドボックス・通信許可リスト・シークレット自動マスクを適用。

### マルチデバイス P2P メッシュ
- **LAN 自動発見と Bluetooth 風ペアリング** — Ed25519 ノード識別、フィンガープリント承認、WebSocket + NAT 越え対応シールド UDP 上のセッション別 AEAD 暗号化。
- **能力カードルーティングとハードピン** — 各ノードのハードウェアと導入済みツールを広告。`--nodes` で厳密固定、`--preferred` でフォールバック付き優先指定。
- **worktree 随行とマルチホップ中継** — ファイルタスクはチェックアウトを実行ノードへ運び、成果物を分割・再開可能に回収。
- **信頼ゾーンとアクチュエータードライバ** — ピア単位の `mesh` / `guarded` / `open` 階層で公開範囲を制御。画面キャプチャ、GUI 入力、カメラ、マイク、サーボ、通知、シリアル MCU ドライバを同梱。

### メモリ・スキル・インターフェース
- **二層メモリと自己進化スキル** — ユーザー嗜好（`USER.md`）とプロジェクト事実（`MEMORY.md`）を分離。セッションツリー（`/fork`）、自動圧縮、`SKILL.md` プレイブック（`panda skill hub`）を提供。
- **キュレーション記憶の階層** — ユーザー自身、アシスタント自身、世界、各プロジェクトについての記憶は Vault 内の可読 Markdown として保持。通常の書き手は統合器だけで、その下にイベントログの真実があります。
- **ハイブリッド検索** — ベクトルと BM25 に時間減衰・重要度・多様性を加え、クエリ拡張と関連グラフの一巡の拡散を併用。決定経路にキーワード表はありません。
- **三段階の自律作業** — 用途ごとに下書き・キュー登録・実行のいずれかを、モデル・予算・時間帯付きで設定。汚染された情報源の上限は隔離実行で、すべての操作は会話と同じ認可カーネルを通ります。
- **リビングパートナー、因果カレンダー、ピアサークル** — 各ノードは名前と一行の自己紹介を持ちます。静かなパートナーチャット、競合確認と24時間取り消しを備えた因果スケジュール束、同意ベースの共有、重複通知の防止、複数 Panda のグループチャットが暗号化メッシュ上で動作し、モバイルは音声優先の入口を提供します。
- **多様な操作面** — Bubble Tea TUI、ゼロ設定 Web コンソール（SSE トレース・トポロジ・カンバン・Web Push）、スクリプト向け `panda ask`、`panda mcp`、実験的 `panda rpc` / `panda voice`。

---

## 🛠️ CLI クイックリファレンス

| コマンド | 説明 |
|---|---|
| `panda` | 対話型ターミナル TUI を起動 |
| `panda ask "<query>"` | 単発の質問・ツール実行・タスク派発（`--agents a,b --mode parallel`） |
| `panda web` | Web コンソールを起動してブラウザを開く（`--lan` で LAN 共有） |
| `panda model` | マルチモデル管理：`status`、`add`、`switch`、`test` |
| `panda nodes` | オンライン機器と能力を表示；`nodes trust <id> mesh\|guarded\|open` |
| `panda pair` | 短縮コード確認で LAN 内の新しい機器をペアリング |
| `panda queue` | 待機中・実行中・レビュー待ちタスクを表示（`--watch` でライブ表示） |
| `panda approve <id>` | 保留中の Tier-2 操作を承認 |
| `panda plan run <file.yaml>` | 複数段・複数機器のパイプラインを実行（`plan example` で雛形生成） |
| `panda task artifact <id>` | タスク成果物の一覧・抽出（`--list`、`--file`、`--out`） |
| `panda session` | 会話セッションの一覧・分岐・再開（`session tree`） |
| `panda card` | 自ノードの能力カードを表示・再スキャン・編集 |
| `panda skill` | `SKILL.md` ワークフロースキルの検索・導入 |
| `panda mcp` · `panda rpc` | MCP stdio サーバー · NDJSON 埋め込みインターフェース |
| `panda update` | 更新確認とインプレース自己更新 |
| `panda doctor` | PATH・設定・アダプター・DB の健全性を診断 |

---

## 🏗️ アーキテクチャ

```
┌─────────────────────────────────────────────────────────────┐
│ cmd/panda      ターミナル TUI · Web コンソール · CLI · 音声  │
├─────────────────────────────────────────────────────────────┤
│ askengine      意図分類 · 管理ツール                         │
│ entry/plan     プロンプト構築 · 多段タスク分解               │
│ commander      3 層実行：Native · Agent · Manual             │
│ defense        段階承認 · サーキットブレーカー · ループ防止  │
│ memory/skills  二層メモリ分離 + 自己進化 SKILL.md            │
├─────────────────────────────────────────────────────────────┤
│ sessions       セッションツリー · 分岐 · 自動圧縮            │
│ auth/updater   サブスク OAuth (PKCE) · 自己更新              │
│ scheduler      能力カード採点 · 遅延加重ルーティング         │
│ trust          ピア別信頼ゾーン（mesh/guarded/open）         │
│ bus/ledger     WS + シールド UDP · セッション AEAD ·         │
│                Ed25519 識別 · 能力カード                     │
│ artifact       分割・再開可能な成果物バンドル                │
│ security       OS サンドボックス · 許可リスト · 秘密マスク   │
│ storage        Pure Go SQLite（WAL モード）                  │
└─────────────────────────────────────────────────────────────┘
```

---

## 📊 プロジェクトステータス

| トラック | 説明 | 状態 |
|---|---|---|
| **タスク交付** | 既存エージェントへの派発、実行追跡、安全復旧、独立検証付きの結果回収 | v0.1.x の最優先軸 |
| **マルチデバイス協調** | P2P メッシュ上のノード横断ルーティングとスケジューリング（セッション AEAD、ペアリング、信頼ゾーン、マルチホップ中継、並列 worktree） | ✅ v0.1.x で提供済み |

機能ごとの検証状況と既知の制限は [docs/status.en.md](docs/status.en.md)、未リリースの変更は [CHANGELOG.ja.md](CHANGELOG.ja.md) を参照してください。

---

## 📜 リリース履歴

新しい順。詳細な変更点は [CHANGELOG.ja.md](CHANGELOG.ja.md) に記載しています。

| バージョン | テーマ |
|---|---|
| **v0.2.1** — "Cynosure" | ライブ協調オンボーディング（環境検知・SSE 思考／ツール設定ブループリント・即時テーマ切替）、タスクと共同作業 UI 刷新、自主探索と下書き保存の改善、DTN 決着修正。 |
| **v0.2.0** — "Cynosure" | キュレーション記憶階層と由来ゲート、自律スケジュール（既定 `tempo: light`）と静かな受信箱、Living Partner、ピアサークル／グループ、コンソール UI 刷新（スキーマ 105）。 |
| **v0.1.7** — "Constellation" | 会話目標のラウンド横断再開、プランの事前確認、TaskSync の端末認可と署名付き配信（スキーマ 77）。 |
| **v0.1.6** — "Constellation" | 完了と復旧の整合性、ステージ受入契約、クリティカルパス優先、Claude Code リレー検出、ハードピン分離、統合コンソール、Go 1.26.11 下限。 |
| **v0.1.5** — "Constellation" | 単一 `network.exposure_mode` スイッチ（既定 loopback）、`verification: unverified` 明示、ローカル高速経路、エージェント実行設定ホットリロード、9 ページ公式サイト。 |
| **v0.1.4** — "Constellation" | 決定的ワークスペース偵察、根拠ベースの完了判定、構造化ヒアリング、ドック統合コンソール、自動起動サービス、ライフサイクルフック。 |
| **v0.1.3** — "Constellation" | コンソール SSE 自動再接続とカーソル追跡、無出力思考中の猶予ウィンドウ、追加インデックス移行（v65）。 |
| **v0.1.2** — "Constellation" | 5 種の権限モード（`auto`/`manual`/`accept-edits`/`plan`/`bypass`）、`panda task add --accept` 検証、接続単位モデル管理、自動起動 PATH 修正。 |
| **v0.1.1** — "Constellation" | OpenAI Responses / Google Gemini ネイティブ対応、CLI/TUI チーム・ノード指定、プロセス間アトミック書込、厳格サンドボックス、コンソール上限保護。 |
| **v0.1.0** — "Constellation" | 初の安定ライン：署名検証付きインストーラー、マルチホップ成果物取得、ID ピン留め、厳格シークレット保護、音声入力、エージェント別モデル固定。 |
| **v0.0.12**（プレビュー）— "Constellation" | 同一プロジェクト並列 worktree、実行中ステアリング（`/queue`/`/inject`）、Control/Workspace/Profile 統合コンソール、プロセス間リース。 |
| **v0.0.11** — "Rendezvous" | セッション別 AEAD、Bluetooth 風 `panda pair`、署名付き発見ビーコン、マルチホップデータ中継、computer-use ドライバ、成果物回収。 |
| **v0.0.10** — "Apoapsis" | LAN 発見とフィンガープリント承認・TOFU、worktree 随行委譲、アクチュエータードライバ、セッションツリー、`panda rpc`、OAuth、OS サンドボックス、AGPL-3.0 デュアルライセンス。 |
| **v0.0.9**（安定）— "Periapsis" | ハイブリッド WS + シールド UDP/DTN、NAT ホールパンチング、遅延加重ルーティング、Ed25519 識別、ライトビルド、承認記憶。 |
| **v0.0.8**（安定ベースライン） | 単一マシン向けマルチエージェント基盤：意図分類、派発、監督ループ、モデル切替、段階承認。 |

---

## 🗺️ ロードマップ

| バージョン | テーマ |
|---|---|
| **v0.0.x** — カーネル | 完了済みの基盤：P2P メッシュ、ペアリング、セッション AEAD、信頼ゾーン、worktree 委譲、アクチュエータードライバ、セッションツリー、OS サンドボックス。 |
| **v0.1.x** — タスク交付 | **実行場所が変わっても、一つの仕事は一つのまま。** 能力に応じた派発、安全復旧、検証根拠と残課題を伴う結果返却を優先。詳細は [docs/product.en.md](docs/product.en.md)。 |
| **v0.2.x** — 自己進化 | **OpenPanda が自らを反復する。** build → gate → 人間マージを通るパッチセット、ノード署名セルフビルド、署名版フォールバック付き `self_evolution.mode`。 |

---

## 🔭 ビジョン

AGI は巨大なクラウドデータセンターの単一頭脳だけに宿るのではなく、人々が所有する機器ネットワークと各ノードの協調の中から立ち上がると考えています。いまは開発者が管理する異種機器とエージェントの確実な実行・検証ループに集中しています。深宇宙衛星や遅延耐性ネットワーク（DTN）は、異なる能力を持つノードが断続的なリンクで協調する同じ課題を極限で示したものです。これは長期的な構想であり、衛星への導入や軌道上での実行検証を示すものではありません。

---

## 📚 ドキュメント

ドキュメント一式は [`docs/`](docs/README.md) にあります：[製品方針](docs/product.en.md)、[プロジェクト現状](docs/status.en.md)、[インストールガイド](docs/install.en.md)、[FAQ](docs/faq.en.md)、[バスプロトコル](docs/protocol.en.md)、[エージェント実行ガイド](docs/agent-execution.ja.md)（5 言語）。

---

## 🤝 コミュニティと貢献

1. [CONTRIBUTING.ja.md](CONTRIBUTING.ja.md)、[SECURITY.ja.md](SECURITY.ja.md)（正本は [SECURITY.md](SECURITY.md)）、[CODE_OF_CONDUCT.ja.md](CODE_OF_CONDUCT.ja.md) をご確認ください。
2. PR 前にローカルで `make gate` を実行してください。
3. 些細でない貢献には CLA への同意が必要です（[CLA.ja.md](CLA.ja.md)；ドキュメント修正と `adapters/` は対象外）。

---

## 📄 ライセンス

OpenPanda はデュアルライセンスで提供されています：

- **コミュニティ版** — [GNU Affero General Public License v3.0 or later](LICENSE)（`AGPL-3.0-or-later`）
- **商用ライセンス** — クローズドソースへの組み込みやホステッド提供向け。詳細は [COMMERCIAL.ja.md](COMMERCIAL.ja.md)

商標および過去の MIT 版については [LICENSING.md](LICENSING.md) を参照してください。利用には [TERMS.ja.md](TERMS.ja.md)（[English](TERMS.md)）が適用されます。
