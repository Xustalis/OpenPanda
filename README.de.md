# 🐼 OpenPanda

**Keine weitere KI — die Schicht, die alle deine KIs steuert.**

Sag Panda, was erledigt werden soll. Panda verteilt die Arbeit auf deine Geräte und vorhandenen Agenten, verlangt Freigaben sowie unabhängige Prüfung und bringt das Ergebnis zurück.

Self-hosted · Peer-to-Peer · kein Anbieter-Relay · ~40 MB RSS · macOS / Linux / Windows

[English](README.md) · [简体中文](README.zh-CN.md) · [日本語](README.ja.md) · [Español](README.es.md) · [Deutsch](README.de.md)

[Website](https://xustalis.github.io/OpenPanda/) · [Dokumentation](docs/README.md)

[![Release](https://img.shields.io/github/v/release/Xustalis/OpenPanda?label=release&color=blue)](https://github.com/Xustalis/OpenPanda/releases)
[![License: AGPL v3](https://img.shields.io/badge/License-AGPL_v3-blue.svg)](LICENSE)
![Go](https://img.shields.io/badge/Go-%E2%89%A51.26-00ADD8)
![Python](https://img.shields.io/badge/Python-%E2%89%A53.10-3776AB)
![Platforms](https://img.shields.io/badge/Plattformen-macOS%20%7C%20Linux%20%7C%20Windows-lightgrey)
![Memory](https://img.shields.io/badge/Speicherbedarf-~40MB%20RSS-brightgreen)
![No Cloud Relay](https://img.shields.io/badge/Cloud--Relay-Keiner-success)

---

## ▶ Demo

![50-Sekunden-Workflow von OpenPanda über mehrere Geräte](site/media/openpanda-demo.gif)

1. **Der Engpass** — manuelles Wechseln zwischen mehreren KI-Fenstern und Rechnern sowie eigenes Nachprüfen, ob „fertig“ wirklich bestandene Tests bedeutet.
2. **Ein Einstieg, parallele Verteilung** — eine zusammengesetzte Anweisung an OpenPanda übergeben; der Plan wird zerlegt und parallel an Online-Geräte verteilt.
3. **Freigabe & Abnahme** — riskante Aktionen warten auf manuelle Freigabe, und Ausführungsergebnis sowie unabhängiger Prüfnachweis bleiben bis zum Abschluss getrennt.

---

## ⚡ Warum OpenPanda?

Du nutzt bereits Claude Code, Codex, OpenCode oder andere Terminal-Agenten. Jeder davon läuft in einem einzigen Terminal auf einer einzigen Maschine, und keiner prüft unabhängig, ob eine Übergabe wirklich bestanden hat. Wenn dein vorhandener Agent die ganze Aufgabe abdeckt, bleib dabei. Setze OpenPanda ein, wenn Arbeit zwischen selbst verwalteten Geräten und Werkzeugen wechselt und du **klare Kriterien → geräteübergreifende Ausführung → unabhängige Abnahme** in einem Auftrag halten willst.

OpenPanda trennt *Ausgabe liefern* strikt von *Prüfung bestehen*:

- **Irreversible Aktionen anhalten** — umkehrbare Schritte laufen autonom; riskante oder externe Eingriffe warten in einer OS-Sandbox auf manuelle Freigabe.
- **Ungeprüfte Arbeit nie still schließen** — Läufe ohne Prüfnachweis werden nicht einfach `done`; Fehlschläge werden samt Ursache neu disponiert.
- **Verbindungsabbrüche überstehen** — P2P-Verbindungen laufen ohne Anbieter-Relay im eigenen Netz; unterbrochene Links puffern und setzen ohne Statusverlust fort.

```
┌─────────────────────────────────────────────────────────────┐
│                      Du: Ein einziger Befehl                │
│             (Terminal-TUI / Web-Konsole / CLI)              │
└──────────────────────────────┬──────────────────────────────┘
                               │
                  ┌────────────▼────────────┐
                  │     🐼 OpenPanda        │
                  │   Routen, Orchestrieren,│
                  │    Prüfen & Absichern   │
                  └────────────┬────────────┘
                               │ Direkte P2P-Links (WS + versiegeltes UDP, keine Cloud)
     ┌─────────────────────────┼─────────────────────────┐
     │                         │                         │
┌────▼──────────────┐   ┌──────▼────────────┐   ┌────────▼────────────┐
│  MacBook (Worker) │   │  Linux-Build-Box  │   │  Raspberry Pi / SBC │
│  - Claude Code    │   │  - Codex / Docker │   │  - 24/7-Daemons     │
└───────────────────┘   └───────────────────┘   └─────────────────────┘
```

**Mitgelieferte Adapter:** Claude Code, OpenAI Codex, OpenCode, Grok Build, DeepSeek Harness, Antigravity, Hermes, Pi, ZCode, OpenClaw sowie eine generische Brücke für beliebige Headless-stdin/stdout-CLIs.

---

## 🚀 Schnellstart

Einzelne statische Go-Binärdatei installieren (~40 MB RSS, keine externen Laufzeitabhängigkeiten):

```bash
# macOS / Linux
curl -fsSL https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.sh | sh

# macOS (Homebrew)
brew install Xustalis/openpanda/openpanda
```

Windows (PowerShell): `irm https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.ps1 | iex`

Initialisieren und starten:

```bash
panda init      # erkennt Hardware & installierte Agenten automatisch
panda           # interaktive Terminal-TUI
panda web       # lokale Web-Konsole
```

Ein zweites Gerät im Netzwerk koppeln:

```bash
panda pair <peer-address>   # Kurzcode auf Gerät B mit `panda pair confirm` bestätigen
```

Aus dem Quellcode: `git clone` und `make build` (Go ≥ 1.26.12, ohne CGO). Update an Ort und Stelle: `panda update`.

---

## ✨ Funktionen

### Orchestrierung & unabhängige Prüfung
- **Intent-Klassifikation & beständige Pläne** — unterscheidet Chat, lokale Abfragen und ausführbare Aufgaben; Pläne erfordern Bestätigung, Ziele lassen sich über Runden fortsetzen.
- **Überwachung & Abnahmeverträge** — bewertet Abschlüsse anhand real ausgeführter Befehle und definierter Prüfungen (`panda task add --accept`) und trennt `done`, `unverified` und `blocked`.
- **Multi-Modell-Failover & Schutzschalter** — mehrere Anbieter pro Knoten mit automatischem Fallback bei Quota/401/403, Schleifenerkennung und Live-Konfiguration je Agent.
- **Parallele Multi-Harness-Läufe** — `panda task add --agents a,b --mode parallel` verteilt eine Anweisung an mehrere Agenten; parallele Aufgaben im selben Repo laufen in isolierten Worktrees.
- **Stufenweise Freigabe & OS-Sandbox** — irreversible Schritte pausieren zur Freigabe; strikte OS-Sandbox, Netzwerk-Allowlists und Geheimnis-Redaktion schützen jeden Lauf.

### Geräteübergreifendes P2P-Mesh
- **LAN-Discovery & Pairing per Kurzcode** — Ed25519-Knotenidentität, Fingerprint-Aufnahme und sitzungsweise AEAD-Verschlüsselung über WebSocket + versiegeltes UDP mit NAT-Traversal.
- **Routing nach Fähigkeitskarten & harte Bindung** — Knoten melden Hardware und Tools; `--nodes` bindet strikt, `--preferred` erlaubt protokollierten Fallback.
- **Reisende Worktrees & Multi-Hop-Relays** — Dateiaufgaben bringen ihren Checkout zum Ausführungsknoten und ziehen segmentierte, fortsetzbare Artefakte über Relays zurück.
- **Trust-Zonen & Aktor-Treiber** — Stufen `mesh`, `guarded` und `open` je Peer; Referenztreiber für Bildschirmaufnahme, GUI-Eingabe, Kamera, Mikrofon, Servo, Benachrichtigung und serielles MCU.

### Speicher, Skills & Oberflächen
- **Zweischicht-Speicher & lernende Skills** — trennt Benutzerpräferenzen (`USER.md`) von Projektfakten (`MEMORY.md`), mit Session-Bäumen (`/fork`), Auto-Kompaktierung und `SKILL.md`-Playbooks (`panda skill hub`).
- **Kuratierte Speicherebenen** — was Panda über dich, über sich selbst, über die Welt und über jedes Projekt weiß, liegt als lesbares Markdown in einem Vault; der Konsolidierer ist sein einziger regulärer Schreiber, darunter ist das Ereignisprotokoll die Wahrheit.
- **Hybride Suche** — Vektoren plus BM25 mit Zeitabfall, Wichtigkeit und Vielfalt, dazu Abfrageerweiterung und ein Schritt über den Beziehungsgraphen; keine Stichworttabelle entscheidet etwas.
- **Autonomes Arbeiten in drei Stufen** — Entwurf, Einreihen oder Ausführen je Zweck, mit eigenem Modell, Budget und Zeitfenster; eine kontaminierte Quelle ist auf isolierte Ausführung begrenzt, und jede Aktion läuft durch denselben Autorisierungskern wie ein Gespräch.
- **Lebendiger Partner, kausaler Kalender und Peer-Kreis** — jeder Knoten hat Namen und Kurzbeschreibung; ruhiger Partner-Chat, kausale Terminbündel mit Konfliktprüfung und 24-Stunden-Undo, Freigabe vor Weitergabe, Deduplizierung von Erinnerungen und direkte Gruppenchats zwischen mehreren Pandas laufen über das verschlüsselte Mesh, ergänzt durch eine sprachorientierte Mobilansicht.
- **Flexible Einstiegspunkte** — Bubble-Tea-TUI, Zero-Config-Web-Konsole (Live-SSE, Topologie, Kanban, Web Push), skriptbares CLI (`panda ask`), `panda mcp`-Stdio-Server sowie experimentelles `panda rpc` und `panda voice`.

---

## 🛠️ CLI-Übersicht

| Befehl | Beschreibung |
|---|---|
| `panda` | Interaktive Terminal-TUI starten |
| `panda ask "<query>"` | Einzelabfrage, Tool-Aufruf oder Aufgaben-Dispatch (`--agents a,b --mode parallel`) |
| `panda web` | Web-Konsole starten und Browser öffnen (`--lan` für LAN-Freigabe) |
| `panda model` | Multi-Modell-Register: `status`, `add`, `switch`, `test` |
| `panda nodes` | Online-Geräte und Fähigkeiten anzeigen; `nodes trust <id> mesh\|guarded\|open` |
| `panda pair` | Neues Gerät im LAN per Kurzcode koppeln |
| `panda queue` | Wartende, laufende und zu prüfende Aufgaben anzeigen (`--watch`) |
| `panda approve <id>` | Ausstehende Tier-2-Aktion freigeben |
| `panda plan run <file.yaml>` | Mehrstufige Pipelines über mehrere Geräte ausführen (`plan example`) |
| `panda task artifact <id>` | Ausgabe-Artefakte auflisten oder extrahieren (`--list`, `--file`, `--out`) |
| `panda session` | Sitzungen auflisten, verzweigen und fortsetzen (`session tree`) |
| `panda card` | Fähigkeitskarte dieses Knotens anzeigen, neu scannen oder bearbeiten |
| `panda skill` | `SKILL.md`-Playbooks durchsuchen, importieren und installieren |
| `panda mcp` · `panda rpc` | Knoten-Tools per MCP-Stdio · NDJSON-Schnittstelle bereitstellen |
| `panda update` | Auf Updates prüfen oder direkt aktualisieren |
| `panda doctor` | PATH, Konfiguration, Adapter und Datenbank prüfen |

---

## 🏗️ Architektur

```
┌─────────────────────────────────────────────────────────────┐
│ cmd/panda      Terminal-TUI · Web-Konsole · CLI · Sprache   │
├─────────────────────────────────────────────────────────────┤
│ askengine      Intent-Klassifikation · Verwaltungstools     │
│ entry/plan     Prompt-Aufbau · mehrstufige Zerlegung        │
│ commander      3-Stufen-Ausführung: Native · Agent · Manual │
│ defense        Freigaben · Schutzschalter · Anti-Loop       │
│ memory/skills  Zweischicht-Speicher + SKILL.md              │
├─────────────────────────────────────────────────────────────┤
│ sessions       Session-Bäume · Forking · Kompaktierung      │
│ auth/updater   OAuth (PKCE) · Selbst-Update                 │
│ scheduler      Fähigkeits-Scoring · latenzgewichtete Routen │
│ trust          Trust-Zonen je Peer (mesh/guarded/open)      │
│ bus/ledger     WS + versiegeltes UDP · Sitzungs-AEAD ·      │
│                Ed25519-Identität · Fähigkeitskarten         │
│ artifact       Segmentierte, fortsetzbare Ausgabepakete     │
│ security       OS-Sandbox · Allowlists · Geheimnis-Schutz   │
│ storage        Reines Go-SQLite (WAL-Modus)                 │
└─────────────────────────────────────────────────────────────┘
```

---

## 📊 Projektstatus

| Spur | Beschreibung | Status |
|---|---|---|
| **Aufgabenübergabe** | Dispatch an installierte Agenten, Verfolgung, sichere Wiederaufnahme und Rückgabe mit unabhängiger Prüfung | v0.1.x-Schwerpunkt |
| **Geräteübergreifende Zusammenarbeit** | Knotenübergreifendes Routing im P2P-Mesh (Sitzungs-AEAD, Pairing, Trust-Zonen, Multi-Hop-Relays, parallele Worktrees) | ✅ In v0.1.x ausgeliefert |

Details je Fähigkeit (verifiziert, nur gebaut, bekannte Grenzen) stehen in [docs/status.en.md](docs/status.en.md); unveröffentlichte Änderungen in [CHANGELOG.de.md](CHANGELOG.de.md).

---

## 📜 Versionsverlauf

Neueste zuerst. Vollständige Hinweise stehen in [CHANGELOG.de.md](CHANGELOG.de.md).

| Version | Thema |
|---|---|
| **v0.2.1** — "Cynosure" | Live-Ko-Kreations-Onboarding (Umgebungserkennung, SSE-Reasoning, Tool-Konzept, Live-Theme), neue Aufgaben-&-Zusammenarbeit-UI, Verbesserungen bei Erkundung/Entwürfen und DTN-Tie-Break-Fix. |
| **v0.2.0** — "Cynosure" | Kuratierte Speicherebenen mit Herkunfts-Gate, autonomer Zeitplan (Standard `tempo: light`) & stiller Posteingang, Living Partner, Peer-Kreis & Gruppen, überarbeitete Konsole (Schema 105). |
| **v0.1.7** — "Constellation" | Ziele lassen sich über Runden fortsetzen; Pläne erfordern Bestätigung; TaskSync ergänzt Geräteautorisierung und signierte Übergaben (Schema 77). |
| **v0.1.6** — "Constellation" | Ehrliche Abschluss- und Wiederherstellungs-Integrität, Stufenverträge, kritischer Pfad, Claude-Code-Relay-Erkennung, harte Gerätebindung, vereinte Konsole, Go 1.26.11. |
| **v0.1.5** — "Constellation" | Einheitlicher Schalter `network.exposure_mode` (Standard loopback), Kennzeichnung `verification: unverified`, lokaler Schnellpfad, Live-Agentenkonfiguration, neunseitige Website. |
| **v0.1.4** — "Constellation" | Deterministischer Workspace-Scout, evidenzbasierte Abschlussprüfung, strukturierte Rückfragen, angedockte Seitenansichten, Benutzerdienst, Lifecycle-Hooks. |
| **v0.1.3** — "Constellation" | Stabile SSE-Wiederverbindung und Cursor-Zeitlinien, Schonfrist vor erster Ausgabe, additiver Index (v65). |
| **v0.1.2** — "Constellation" | Fünf Berechtigungsmodi (`auto`/`manual`/`accept-edits`/`plan`/`bypass`), `panda task add --accept`-Prüfungen, gruppierte Modellverbindungen, Autostart-PATH-Fix. |
| **v0.1.1** — "Constellation" | Native Clients für OpenAI Responses und Google Gemini, CLI/TUI-Team- & Knotenparität, atomare Schreibvorgänge, strikte Sandbox, Stream-Obergrenzen. |
| **v0.1.0** — "Constellation" | Erste stabile Linie mit gehärteten Installern, Multi-Hop-Artefaktabruf, Identitäts-Pinning, striktem Geheimnisschutz, Konsolen-Diktat und festen Agentenmodellen. |
| **v0.0.12** (Vorschau) — "Constellation" | Parallele Worktrees im selben Projekt, Live-Steuerung (`/queue`/`/inject`), konsolidierte Konsole Control/Workspace/Profile, Prozess-Leases. |
| **v0.0.11** — "Rendezvous" | Ausgehandeltes Sitzungs-AEAD, Bluetooth-artiges `panda pair`, signierte Beacons, Multi-Hop-Datenrelay, Computer-Use-Treiber (`screen_capture`/`gui_input`), abrufbare Artefakte. |
| **v0.0.10** — "Apoapsis" | LAN-Discovery mit Fingerprint & TOFU, Worktree-Delegation, Aktor-Treiber, Session-Bäume, `panda rpc`, OAuth, OS-Sandbox, AGPL-3.0-Doppellizenz. |
| **v0.0.9** (stabil) — "Periapsis" | Hybrider WS- + versiegelter UDP/DTN-Transport, NAT-Hole-Punching, latenzgewichtetes Routing, Ed25519-Identität, Lite-Builds, gemerkte Freigaben. |
| **v0.0.8** (stabile Basis) | Einzelrechner-Basis für Multi-Agent-Orchestrierung: Intent-Klassifikation, Dispatch, Überwachung, Modell-Failover, stufenweise Freigabe. |

---

## 🗺️ Roadmap

| Version | Thema |
|---|---|
| **v0.0.x** — der Kernel | Abgeschlossenes Fundament: P2P-Mesh, Pairing, Sitzungs-AEAD, Trust-Zonen, Worktree-Delegation, Aktor-Treiber, Session-Bäume und OS-Sandbox. |
| **v0.1.x** — Aufgabenübergabe | **Die Aufgabe bleibt dieselbe, auch wenn sich der Ausführungsort ändert.** Schwerpunkt auf passender Zuweisung, sicherer Wiederaufnahme und geprüfter Übergabe. Siehe [docs/product.en.md](docs/product.en.md). |
| **v0.2.x** — Selbstevolution | **OpenPanda iteriert über sich selbst.** Agenten-Patch-Sets über Build → Gate → Human-Merge, knoten-signierte Self-Builds und `self_evolution.mode` mit signiertem Fallback. |

---

## 🔭 Vision

Wir glauben, dass AGI nicht allein als monolithisches Gehirn in einem einzigen Cloud-Rechenzentrum entsteht, sondern in der Zusammenarbeit heterogener Knoten auf den Geräten, die Menschen selbst betreiben. Heute konzentriert sich OpenPanda auf diesen verlässlichen lokalen Ausführungs- und Prüfkreislauf im Entwickleralltag. Satelliten im tiefen Raum und unterbrochene Netze (DTN) zeigen dasselbe Koordinationsproblem im Extrem: unterschiedliche Fähigkeiten, zeitweilig getrennte Verbindungen. Das bleibt eine langfristige Vision — kein unterstützter Einsatz und kein Nachweis einer Ausführung im Orbit.

---

## 📚 Dokumentation

Die vollständige Dokumentation liegt unter [`docs/`](docs/README.md): [Produktlinie](docs/product.en.md), [Projektstatus](docs/status.en.md), [Installationsanleitung](docs/install.en.md), [FAQ](docs/faq.en.md), [Bus-Protokoll](docs/protocol.en.md) und [Agenten-Ausführung](docs/agent-execution.de.md) (5 Sprachen).

---

## 🤝 Mitwirken

1. Lies [CONTRIBUTING.de.md](CONTRIBUTING.de.md), [SECURITY.de.md](SECURITY.de.md) (maßgeblich: [SECURITY.md](SECURITY.md)) und [CODE_OF_CONDUCT.de.md](CODE_OF_CONDUCT.de.md).
2. Führe vor einem Pull Request lokal `make gate` aus.
3. Nichttriviale Beiträge erfordern die Zustimmung zum [CLA](CLA.de.md) (Dokumentation und `adapters/` sind ausgenommen).

---

## 📄 Lizenz

OpenPanda steht unter dualer Lizenz:

- **Community** — [GNU Affero General Public License v3.0 oder später](LICENSE) (`AGPL-3.0-or-later`)
- **Kommerziell** — proprietäre Lizenz für Closed-Source-Einbettung oder gehostete Angebote; siehe [COMMERCIAL.de.md](COMMERCIAL.de.md)

Markenhinweise und frühere MIT-Versionen stehen in [LICENSING.md](LICENSING.md). Die Nutzung unterliegt [TERMS.de.md](TERMS.de.md) ([English](TERMS.md)).
