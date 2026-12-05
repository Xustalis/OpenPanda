# 🐼 OpenPanda

**Keine weitere KI — die Schicht, die alle deine KIs steuert.**

Sag Panda, was erledigt werden soll. Panda verteilt die Arbeit auf deine Geräte und vorhandenen Agenten, verlangt Freigaben sowie unabhängige Prüfung und bringt das Ergebnis zurück.

[English](README.md) · [简体中文](README.zh-CN.md) · [日本語](README.ja.md) · [Español](README.es.md) · [Deutsch](README.de.md)

[![Release](https://img.shields.io/github/v/release/Xustalis/OpenPanda?label=release&color=blue)](https://github.com/Xustalis/OpenPanda/releases)
[![License: AGPL v3](https://img.shields.io/badge/License-AGPL_v3-blue.svg)](LICENSE)
![Go](https://img.shields.io/badge/Go-%E2%89%A51.26-00ADD8)
![Python](https://img.shields.io/badge/Python-%E2%89%A53.10-3776AB)
![Platforms](https://img.shields.io/badge/Plattformen-macOS%20%7C%20Linux%20%7C%20Windows-lightgrey)
![Memory](https://img.shields.io/badge/Speicherbedarf-~40MB%20RSS-brightgreen)
![No Cloud Relay](https://img.shields.io/badge/Cloud--Relay-Keiner-success)

## Wann sich Panda lohnt

KI-Agenten können längst echte Arbeit leisten, doch Menschen bleiben oft manuelle Vermittler — Fehler zwischen Fenstern kopieren, mehrere Rechner im Blick behalten und selbst nachprüfen, ob „fertig“ wirklich bestandene Tests bedeutet. Wenn dein vorhandener Agent oder Harness die ganze Aufgabe abdeckt, bleib dabei. Panda lohnt sich, wenn Arbeit zwischen selbst verwalteten Geräten und verschiedenen Agenten wechselt und du **klare Kriterien → geräteübergreifende Ausführung → unabhängige Abnahme** in einem Auftrag bündeln willst.

OpenPanda trennt *Ausgabe liefern* strikt von *Prüfung bestehen*: riskante Aktionen warten auf manuelle Freigabe, ungeprüfte Läufe werden nicht stillschweigend geschlossen und Verbindungsabbrüche werden ohne Verlust des Aufgabenstatus gepuffert und fortgesetzt. Der [Schwerpunkt von v0.1.x](docs/product.en.md) ist genau dieser verlässliche Ablauf — ganz ohne herstellerbetriebenen Scheduler oder Relay.

## ▶ 50-Sekunden-Demo über mehrere Geräte

![50-Sekunden-Vorschau des geräteübergreifenden OpenPanda-Workflows](site/media/openpanda-demo.gif)

[Vollständiges 50-Sekunden-Video (MP4, 6,5 MB)](site/media/openpanda-demo.mp4) · [Screenshot der Konsole](site/media/console-task.webp) · [Einzelbild des Terminals](site/media/terminal-ask.webp)

Drei Akte in 50 Sekunden: (1) der tägliche Engpass beim manuellen Wechseln zwischen mehreren KI-Fenstern und Rechnern; (2) eine zusammengesetzte Aufgabe über einen einzigen Einstieg an OpenPanda übergeben, sodass sie automatisch zerlegt und parallel an mehrere Online-Geräte verteilt wird; (3) den Kreis schließen mit ausdrücklicher Freigabe für riskante Schritte und unabhängigem Prüfnachweis, bevor die Aufgabe als abgeschlossen gilt.

---

## ⚡ Warum OpenPanda?

Heutige KI-Coding-Assistenten (**Claude Code, OpenAI Codex, Grok Build, OpenCode**) sind enorm leistungsfähig, jedoch **in einem einzelnen Terminal auf einer einzigen Maschine gefangen**.

In der Praxis besteht dein täglicher Arbeitsablauf jedoch aus heterogenen Geräten:
- Ein leichtes **Laptop** zum Entwerfen von Ideen und Prüfen von Code.
- Eine **Workstation oder ein Linux-Server** mit leistungsstarken CPUs/GPUs für schwere Builds, Docker und KI-Training.
- Ein **Raspberry Pi oder SBC** für 24/7-Hintergrunddienste, Sensoren und IoT.

**OpenPanda schließt diese Lücke.** Es ersetzt bestehende CLI-Agenten nicht, sondern **stellt sie an**:

```
┌─────────────────────────────────────────────────────────────┐
│                      Du: Ein einziger Befehl                │
│             (Terminal-TUI / Web-Konsole / Sprache)          │
└──────────────────────────────┬──────────────────────────────┘
                               │
                  ┌────────────▼────────────┐
                  │     🐼 OpenPanda OS     │
                  │   Routen, Orchestrieren,│
                  │    Prüfen & Absichern   │
                  └────────────┬────────────┘
                               │ Direkte P2P-Links (WS + versiegeltes UDP, keine Cloud)
     ┌─────────────────────────┼─────────────────────────┐
     │                         │                         │
┌────▼──────────────┐   ┌──────▼────────────┐   ┌────────▼────────────┐
│  MacBook (Worker) │   │  Linux-Build-Box  │   │  Raspberry Pi / SBC │
│  - Schnelle Tests │   │  - Schwere Builds │   │  - GPIO / Sensoren  │
│  - Claude Code    │   │  - Codex / Docker │   │  - 24/7-Daemons     │
└───────────────────┘   └───────────────────┘   └─────────────────────┘
```

Du gibst eine Anweisung von **irgendeinem** Gerät aus. OpenPanda analysiert die Aufgabe, delegiert sie an das Gerät mit den passenden Werkzeugen und Rechenressourcen, überwacht den ausführenden Agenten, prüft das Ergebnis und streamt die fertige Ausgabe zurück.

---

## 🔧 Neu in v0.1.7

Gesprächsziele lassen sich über mehrere Runden fortsetzen. Pläne werden nach Bestätigung ausgeführt. TaskSync unterstützt Geräteautorisierung und signierte Übergaben. Bestehende Datenbanken werden automatisch auf Schema 77 aktualisiert.

## 🔧 Neu in v0.1.6

In v0.1.6 enthalten. Ein roter Faden: eine Ausführung ist ehrlich darüber, was sie abgeschlossen hat — Abschluss, Wiederherstellung und Stufenverträge richten sich nach der tatsächlich geleisteten Arbeit.

- **Integrität von Abschluss und Wiederherstellung** — bekannte unvollständige Arbeit kann nicht durch Genehmigung abgeschlossen werden, externe Blockaden benötigen geänderte Eingaben, und ein teilweiser oder unterbrochener Lauf wird weder als Erfolg gemeldet noch stillschweigend auf einem anderen Agenten wiederholt. Die Wiederherstellung benennt ihre Strategie, und native Prüfpunkte überstehen die begrenzte Fortsetzung.
- **Stufenverträge und kritischer Pfad** — eine Stufe trägt `acceptance`, `success_definition`, `tools_policy`, `max_turns` und ein Ergebnis `blocked` durch die Planumsetzung; unabhängige lokale Zweige laufen parallel und bereite Stufen werden innerhalb fairer Queue-Slots nach einer gewichteten Heuristik des kritischen Pfads geordnet.
- **Claude-Code-Relays, Read-only-Läufe und Belege** — die Modellerkennung liest die Anbieterliste von CC Switch schreibgeschützt, während der Dispatch den nativen Relay-Endpunkt des Knotens behält; eine Aufgabe erklärt, ob sie schreiben darf, und Fragen zum Repository verlangen Quellbelege.
- **Ein Geräte-Pin bleibt von einer Präferenz getrennt** — `--nodes`, die Geräteauswahl der Konsole und `task_submit.node` pinnen den Knoten hart; `--preferred` bleibt ein weicher Hinweis, der mit `route_fallback` zurückfallen darf, und ein fehlgeschlagener Handshake nennt, ob Secret, Uhr oder Identität nicht übereinstimmten.
- **Eine Konsolenfläche und Go 1.26.11** — Seitenunterhaltungen, Übersicht und Benachrichtigungen teilen eine Fläche; die Toolchain-Untergrenze steigt, um GO-2026-6859 zu umgehen. Konfiguration, gespeicherte Daten und Wire-Format bleiben unverändert, das Schema bleibt bei v67 — keine Migration und kein neues Frame.

## 🔧 Neu in v0.1.5

In v0.1.5 enthalten. Ein roter Faden: keine Oberfläche behauptet mehr, als die Maschine getan hat — weder Bindung noch Urteil noch Antwort.

- **Die Reichweite des Knotens ist ein Schalter** — `network.exposure_mode` (`loopback` · `lan` · `public`, Konfigurationen vor 0.1.5 werden als `legacy` gelesen) schreibt beim Laden `listen_addr`, `panel_addr`, `udp_listen` und `discovery_*` um, sodass `panda doctor`, die Fähigkeitskarte und die tatsächlichen Sockets nicht auseinanderlaufen können. Eine Neuinstallation lauscht nur auf Loopback, und `public` lädt ohne stabiles `shared_secret` und `panel_token` gar nicht erst.
- **Ungeprüfte Arbeit sagt es** — ein Agent-Lauf ohne Supervisor und ohne Abnahmevertrag trägt `verification: unverified` statt eines schlichten `done`; ein Lauf ohne Ausgabe und ohne geänderte Datei geht in die Prüfung, und ein delegiertes Ergebnis, dessen Prüfungen am Ursprung blieben, wird genauso gekennzeichnet.
- **Kleine Anweisungen laufen lokal** — „öffne die Web-Konsole“, „starte den Web-Dienst“ oder „zeig den Status“ treffen eine geschlossene Tabelle ganzer Sätze und führen dieses Binary direkt aus: 45 s Obergrenze, keine Shell, argv nur aus der Tabelle. Fragen und zusammengesetzte Anweisungen bleiben auf dem Task-Pfad, ein lokaler Fehler fällt ebenfalls dorthin zurück.

- **Eine Produktwebsite mit neun Seiten** — Überblick, Funktionen, Dokumentation, Download, Änderungen, Status, Sicherheit, Community und FAQ, mit echten Konsolenbildern und einer 81-sekündigen Aufnahme statt einer gezeichneten Attrappe.
- **Agent-Ausführung lässt sich live konfigurieren** — `routing.agent_models`, `routing.subagent_models`, `routing.agent_concurrency` und die Delegationsgrenzen werden geprüft, unter Einstellungen → Ausführung geändert und ohne Neustart auf die laufende Engine angewandt; [`docs/agent-execution.md`](docs/agent-execution.md) liegt in fünf Sprachen vor.
- **Lange Werkzeugschleifen bleiben im Kontextfenster** — ein Ergebnis ist auf 12.000 Runen begrenzt, der gesamte Verlauf auf 12.000–64.000, mit gezielter Erholung bei Überlauf und Eindämmung von Panics. Ask-Runden werden persistiert (Schema v67), die Zusammenfassungszustellung wiederholt und der MCP-stdio-Transport begrenzt und redigiert.
- **Sandbox und Pairing haben klare Einstiege** — `sandbox.mode` wird über Einstellungen, `/sandbox` und `panda config sandbox get|set` gemeinsam in Konfiguration, laufende Konfiguration und prozessweite Richtlinie geschrieben; eingehende Pairing-Anfragen erscheinen in Konsole, TUI und `panda status`, und LAN-Discovery nennt den Grund für eine leere Peer-Liste.
- **Speichereditionen sind sicher** — Tagesprotokolle, Suchisolation, Versionsprüfung und Graph-Provenienz wurden in einem Durchgang gehärtet.

## 📊 Projektstatus

| Linie | Beschreibung | Stand |
|---|---|---|
| **Multi-Agenten-Orchestrierung** | Mehrere Terminal-Agenten beauftragen und steuern: Dispatch, Überwachung, Failover, Freigabe | ✅ Aktueller Schwerpunkt |
| **Mehrgeräte-Zusammenarbeit** | Knotenübergreifendes Task-Routing und Scheduling über ein P2P-Mesh | ✅ Bis v0.1.6 ausgeliefert: AEAD pro Sitzung, Bluetooth-artiges Pairing, Vertrauensstufen, Multi-Hop-Relays und parallele Ausführung desselben Projekts über Pfad-Scopes und isolierte Worktrees |

Die Details je Fähigkeit —was verifiziert, was nur gebaut ist und die bekannten Grenzen— stehen im [Projektstatus](docs/status.md); nach dem Tag gemergte Arbeit listet `[Unreleased]` in [CHANGELOG.md](CHANGELOG.md).

## 🌟 Was kann OpenPanda?

### 1. 🌐 Heterogene P2P-Gerätezusammenarbeit
- **Geräteübergreifender Status (bis v0.1.6 ausgeliefert)**: AEAD pro Sitzung, Bluetooth-artige Kopplung, Vertrauensstufen, Multi-Hop-Relays und parallele Ausführung im selben Projekt über pfadbezogene Lanes und isolierte Worktrees.
- **LAN-Discovery + Bluetooth-artige Kopplung**: Knoten finden sich im LAN mit fingerprint-bestätigter Aufnahme; `panda pair` fügt ein Gerät über einen auf beiden Seiten bestätigten Kurzcode hinzu, und `panda nodes verify` pinnt den Ed25519-Schlüssel jedes Peers.
- **Dynamische Fähigkeitskarten**: Jeder Knoten erfasst automatisch sein Hardwareprofil (CPU, RAM, OS) und verfügbare Agenten.
- **Intelligente Aufgabenverteilung**: Routet nach gemessener Kapazität — schwere Kompiliervorgänge an leistungsstarke Server, Sensoraufgaben an Edge-Knoten; `panda nodes drain` entfernt einen Knoten für Wartung.
- **Worktree-reisende Delegation**: Eine an einen anderen Knoten delegierte Datei-Aufgabe trägt ihren Checkout hin und bringt das Ergebnis zurück.
- **Multi-Hop-Mesh**: Harte Pins (`--preferred`, Stufen-`node:`) und die Kontext-/Artefakt-Datenebene routen über mehrere Relays in einem Teilmesh: Ein Knoten zwei Hops entfernt wird über den gegossipelten Link-State adressiert, und ein Executor ohne Origin-Erreichbarkeit holt Snapshot und Inputs über den Hop, der ihm die Aufgabe übergab.
- **Aktor-Dispatch**: Aufgaben betätigen physische Aktuatoren auf dem Knoten mit der Hardware — `drivers/` liefert sieben Referenztreiber mit (Servo, Mikrofon, Kamera, Benachrichtigung, serieller MCU, Screen-Capture, GUI-Eingabe), mit `.ps1`-Varianten für das Desktop-Trio, sodass Standard-Windows-Knoten kein git-bash brauchen.
- **Computer-use-Paar**: Ein Knoten mit Desktop-Session bewirbt `hardware:screen_capture` (Screenshot des Bildschirms) und `hardware:gui_input` (Klick, Tippen, Taste, Scrollen — Tier 2, weil ein Klick nicht ungeschehen gemacht werden kann), sodass der Agent auf dieser Maschine seine GUI sehen und bedienen kann; headless Daemons behaupten nie einen Bildschirm, den sie nicht sehen können. Bildschirminhalte fließen nur zwischen mesh-vertrauten Knoten.
- **Abrufbare Artefakte**: Was eine Aufgabe produziert (ein Screenshot, eine Reportdatei) wird gepackt und zurückgeholt: `panda task artifact <id>` listet und entpackt es, die Konsole zeigt Bilder und Text inline.
- **Privates P2P-Netzwerk**: Direkte Kommunikation über authentifizierte WebSockets (pro Verbindung ausgehandelte AEAD-Verschlüsselung im signierten Hello) und eine verschlüsselte UDP-Datenebene mit NAT-Traversal. Dein Code und Kontext verlassen niemals deine Geräte.
- **Trust-Zonen**: Jeder Peer trägt eine vom Betreiber gesetzte Stufe (`panda nodes trust <id> mesh|guarded|open`), die begrenzt, was eine delegierte Aufgabe ihm offenlegen darf und wie eingehende Arbeit von ihm zugelassen wird; Bildschirminhalte sind durchgehend mesh-exklusiv — eine Abstufung des Vertrauens kappt eine laufende Screen-Übertragung mitten im Flug.

### 2. 🤖 Universelle Agenten-Orchestrierung & Ausfallsicherung
- **Vorkonfigurierte Adapter**: Zehn dedizierte Adapter (Claude Code, OpenAI Codex, OpenCode, Grok Build, DeepSeek Harness, Antigravity, Hermes, Pi, OpenClaw und ZCode). Eine konfigurierbare generische Brücke bindet jede weitere headless CLI ein.
- **Multi-Modell-Registry & transparentes Failover**: `panda model add|switch|test` verwaltet mehrere Provider pro Knoten hinter einem Health-Breaker; bei aufgebrauchten Kontingenten oder ungültigen Schlüsseln (401/403) wird automatisch ein Ausweichmodell injiziert und die Aufgabe läuft weiter.
- **Multi-Harness-Läufe**: `panda task add --agents a,b --mode parallel` verteilt eine Anweisung als Plan an mehrere Agenten und sammelt die Urteile ein.
- **Vollständige Transparenz**: Verfolge Bash-Befehle, Dateiänderungen und Werkzeugaufrufe live im Terminal oder Browser.
- **Geschwister-Nachrichtenbrett** (experimentell): Aufgaben unter demselben Plan oder Elternteil tauschen kurze Notizen (eine Statuszeile, ein Befund, ein Verweis auf erzeugte Dateien) über ein begrenztes Slot-Board aus; jeder Agent liest beim nächsten Durchlauf, was seine Peers posteten, statt auf deren Ergebnisse zu blockieren — ein Budget pro Episode verhindert, dass der Kanal zum Geplauder wird.

### 3. 🛡️ Autonome Sicherheit & menschliche Freigabe (Human-in-the-Loop)
- **Gestufte Risikobewertung**: Sichere, umkehrbare Aktionen (Code lesen, kompilieren, Tests ausführen) laufen autonom durch.
- **Interaktive Freigabepforten**: Irreversible Aktionen (`git push`, Datenbankänderungen, Dateilöschungen) pausieren sicher für deine Bestätigung.
- **Schutz vor Endlosschleifen**: Aktive Sicherungen verhindern unkontrollierten Token-Verbrauch bei Fehlversuchen.

### 4. 🧠 Zweischichtiger Speicher & lernende Fähigkeiten
- **Strikte Speichertrennung**: Persönliche Präferenzen (`USER.md`) sind strikt vom Projektkontext (`MEMORY.md`) isoliert.
- **Selbstverbessernde Fähigkeiten**: Erfolgreiche Abläufe werden in `SKILL.md`-Leitfäden gespeichert und mit jeder Nutzung präziser.
- **Skills Hub & autonome Erkennung**: Ein kuratierter Offline-Katalog (`panda skill hub`), Import aus Pfad, URL oder Archiv (`panda skill import`), und ein Assistent, der den Skill, den eine Aufgabe braucht, während des Laufs selbst findet und installiert.
- **Projektkontext-Roaming**: Bei der Aufgabenübergabe reisen Projektspeicher und Arbeitsbaum-Zusammenfassungen automatisch mit.

### 5. 🖥️ Einheitliche Schnittstellen & Einbettung
- **Interaktive Terminal-TUI**: Bubble Tea mit Vollbild-Alternate-Screen-Modus, Tastaturnavigation, Erststarts-Assistent, Live-Fortschritt und Richtungswechsel während der Ausführung; `PANDA_CLASSIC_REPL=1` hält die klassische Zeilen-REPL bereit.
- **Integrierte Web-Konsole**: Kanban-Board, Echtzeit-SSE-Streaming, Skills-Verwaltung, Sitzungsabbruch und automatische Anmeldung; `panda web --lan` teilt sie im LAN hinter einem temporären Token, inklusive Web-Push-Benachrichtigungen.
- **Spracheingabe** (experimentell): `panda voice` führt die Schleife Wake → Transkribieren → Dispatchen → Vorlesen über die mitgelieferten `extensions/voice`-Sidecar-Skripte aus (braucht eigene Python-Abhängigkeiten).
- **Skriptfähige CLI**: Schnelle Befehle wie `panda ask` zur nahtlosen Einbindung in eigene Skripte.
- **Selbstaktualisierung**: `panda update check|apply` (oder `panda upgrade`) prüft ein bereitgestelltes Binary und tauscht es vor Ort aus.
- **Sitzungsbäume & Forking**: `panda session fork <id> --at N` gabelt die Konversation an beliebigem Turn; in einem Repo wird der Kind-Worktree vom Eltern-Branch abgezweigt und erbt erzeugten Code. `panda session tree` zeigt die Familie, `/fork` tut dasselbe in REPL/TUI.
- **Auto-Kompaktierung**: Überlaufende Historie wird zu einem modellgeschriebenen Rollsummary gefaltet statt verworfen — der gespeicherte Verlauf bleibt vollständig.
- **`panda mcp`**: Stellt die eigenen Werkzeuge des Knotens (Aufgaben, Speicher, Skills …) als MCP-stdio-Server bereit, sodass jeder MCP-fähige Agent den Knoten über das Standardprotokoll steuern kann.
- **`panda rpc`** (experimentell): NDJSON-over-stdio-Einbettungsoberfläche (`status`, Streaming-`ask`, `session.*`); `scripts/panda_rpc.py` ist ein stdlib-Referenzclient.
- **Abo-OAuth** (experimentell): `panda auth login anthropic` meldet Claude Pro/Max per PKCE an und erneuert Token transparent.

### 6. 🪶 Extrem leichtgewichtig (~40MB Speicher im Leerlauf)
- Einzelne statische Go-Binärdatei ohne externe Laufzeitabhängigkeiten (reines Go SQLite im WAL-Modus).
- Läuft mühelos auf 20\$-Einplatinencomputern bis hin zu großen Clustern.

---

## 📦 Installation

**macOS / Linux:**
```bash
curl -fsSL https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.sh | sh
```

**macOS (Homebrew):**
```bash
brew install Xustalis/openpanda/openpanda
```

**Windows (PowerShell):**
```powershell
irm https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.ps1 | iex
```

**Aus dem Quellcode** (Go ≥ 1.26, ohne CGO — sauberes Cross-Compiling):
```bash
git clone https://github.com/Xustalis/OpenPanda.git && cd OpenPanda
make build && ./bin/panda init
```

Bereits installiert? `panda update` aktualisiert vor Ort; deine Daten bleiben erhalten.

## 🚀 Schnellstart

### Schritt 2: Knoten initialisieren

```bash
panda init
```
*Der Einrichtungsassistent konfiguriert den Knotennamen, Modellanbieter (DeepSeek, Claude, OpenAI, Ollama etc.) und erstellt die Fähigkeitskarte.*

### Schritt 3: OpenPanda starten

- **Interaktive TUI starten:**
  ```bash
  panda
  ```
- **Web-Konsole starten (öffnet automatisch im Browser):**
  ```bash
  panda web
  ```
Wähle ein vertrautes Projekt und bitte Panda: „Führe die Projekttests aus und liefere die Fehlerfälle und die Originalausgabe zurück. Ändere keinen Quellcode.“ Prüfe die ausgeführten Schritte, die Ausgabe und den Prüfstatus im ursprünglichen Gespräch.

### Zweites Gerät verbinden

1. Auf Gerät A: `panda pair <Adresse-von-Gerät-B>` ausführen (Kopplungscode wird angezeigt).
2. Auf Gerät B: `panda pair confirm` ausführen, um denselben Code zu bestätigen und beizutreten.

Probiere dieselbe Aufgabe auf einem gekoppelten Build-Rechner mit passender Testumgebung und installiertem Agenten aus.

---

## 🛠️ Befehlsübersicht

| Befehl | Beschreibung |
|---|---|
| `panda` | Vollständige interaktive Bubble Tea TUI starten |
| `panda ask "<anfrage>"` | Direkt ausführen: antworten, Werkzeug nutzen oder delegieren (`--agents a,b --mode parallel` für einen Multi-Agenten-Lauf) |
| `panda web` | Eingebettete Web-Konsole starten und Browser öffnen (`--lan` zum Teilen) |
| `panda voice` | Dem Knoten etwas sagen statt tippen (experimentell) |
| `panda model` | Multi-Modell-Registry: `status`, `add`, `switch`, `test` |
| `panda nodes` | Verbundene Geräte und Fähigkeiten anzeigen; `nodes trust <id> mesh\|guarded\|open` pinnt die Peer-Stufe |
| `panda pair` | Neues Gerät per LAN koppeln (Kurzcode auf beiden Seiten bestätigt) |
| `panda queue` | Wartende, laufende und zu genehmigende Aufgaben anzeigen (`--watch` für Live-Updates) |
| `panda approve <id>` | Ausstehende irreversible Stufe-2-Aktion freigeben |
| `panda plan run <datei.yaml>` | Mehrstufige, geräteübergreifende Pipelines (`plan example` erzeugt eine Vorlage) |
| `panda task board <id>` | Geschwister-Nachrichtenboards einer Aufgabe anzeigen (Plan-/Eltern-Scope plus Kinder) |
| `panda task artifact <id>` | Ausgabe-Artefakt einer Aufgabe auflisten oder entpacken (`--list`, `--file <pfad>`, `--out <verz>`) |
| `panda session` | Sitzungen auflisten, forken und fortsetzen (`session tree` zeigt die Familie) |
| `panda project list` | Workspace-Projekte und Kontext verwalten |
| `panda card` | Fähigkeitskarte dieses Knotens anzeigen, neu scannen und bearbeiten |
| `panda skill` | Workflow-Fähigkeiten durchsuchen, importieren und installieren (Hub, URL oder Datei) |
| `panda auth login` | Modell-Abo per OAuth anmelden (z. B. `anthropic`) |
| `panda mcp` · `panda rpc` | Eigene Werkzeuge des Knotens per MCP stdio bereitstellen · NDJSON-Einbettung |
| `panda update` | Nach Updates suchen oder vor Ort selbst aktualisieren (`upgrade` wendet direkt an) |
| `panda doctor` | PATH, Konfiguration, Adapter und Datenbank prüfen |
| `panda version` | Aktuelle Binärversion ausgeben |

---

## 🏗️ Architektur

Webkonsole, TUI und CLI nutzen dieselbe Aufgabenverwaltung. `entry` ordnet Anfragen ein, `scheduler` wählt anhand von Fähigkeiten und Latenz einen Knoten. `commander` führt einen lokalen Befehl aus, beauftragt einen Agenten oder fordert einen manuellen Eingriff an.

`bus` verbindet Knoten über WebSocket oder verschlüsseltes UDP. `ledger` verwaltet ihre Fähigkeiten, `trust` regelt die Freigabe von Daten für einzelne Peers. Aufgaben und Ereignisse liegen in SQLite im WAL-Modus.

## 📜 Versionsgeschichte

Veröffentlichte Versionen, neueste zuerst. Die vollständigen Einträge mit jeder Korrektur stehen in [CHANGELOG.md](CHANGELOG.md).

| Version | Thema |
|---|---|
| **v0.1.7** (aktuell) — "Constellation" | Gesprächsziele lassen sich über mehrere Runden fortsetzen. Pläne werden nach Bestätigung ausgeführt. TaskSync unterstützt Geräteautorisierung und signierte Übergaben. Bestehende Datenbanken werden automatisch auf Schema 77 aktualisiert. |
| **v0.1.6** — "Constellation" | Das Patch, das eine Ausführung ehrlich über ihren Abschluss macht: Genehmigung beendet keine bekannt unvollständige Arbeit, die Wiederherstellung benennt ihre Strategie statt die Replay-Sicherheit aus einem Exit-Code abzuleiten, und eine Stufe trägt ihren Abnahmevertrag durch die Planumsetzung. Claude-Code-Relays einschließlich CC Switch funktionieren ohne offiziellen Anthropic-Schlüssel, Read-only-Läufe nennen ihre Grenze, Antworten zum Repository belegen sich mit Quellcode, ein harter Geräte-Pin bleibt von einer Präferenz getrennt und die Konsole führt Seitenunterhaltungen, Übersicht und Benachrichtigungen auf einer Fläche zusammen. Die Go-Untergrenze steigt wegen GO-2026-6859 auf 1.26.11. Konfiguration, Daten und Wire-Format bleiben unverändert, das Schema bleibt bei v67 — keine Migration und kein neues Frame. |
| **v0.1.5** — "Constellation" | Der Patch, in dem keine Oberfläche mehr behauptet, als die Maschine getan hat: ein einziges `network.exposure_mode` leitet alle lauschenden Sockets ab, sodass eine Neuinstallation nur Loopback bindet statt aller Interfaces; ein Agent-Lauf ohne Supervisor und Vertrag meldet `verification: unverified` statt eines schlichten done; und eine knappe Anweisung an die eigene Konsole oder den Doctor läuft lokal, ohne Modellaufruf und ohne Task-Zeile. Ein delegierter Lauf überlebt den Abbruch der Peer-Verbindung, mehrere Wartende auf eine Task erhalten das Ergebnis, und Sicherheitsdokumentation und Website wurden dort neu geschrieben, wo sie falsch geworden waren. Konfiguration, Daten und Wire-Format bleiben unverändert — keine Migration, kein neuer Frame. |
| **v0.1.4** — "Constellation" | Der Patch, der die Arbeit überprüfbar und die Konsole zu einem Ort macht: jeder Agent-Lauf beginnt mit einer deterministischen Workspace-Karte — Git-Zustand, Aufbau, Sprachmix, Schlüsseldateien und die Build- und Verifikationsbefehle des Projekts —, die auch die Klassifizierung speist, sodass Umfang, Dauer und Turn-Budgets aus dem echten Repository kommen; die Fertigstellung wird an den tatsächlich ausgeführten Befehlen, fehlgeschlagenen Werkzeugergebnissen und daran gemessen, ob ein deklarierter Verifikationseintrag lief, sodass ein „Tests bestanden“ ohne Beleg keine Fertigstellung ist; lange und hochkomplexe Aufgaben erhalten passende Turn- und Zeitbudgets, ein laufender Werkzeugaufruf wird nicht mehr als Hänger missverstanden, und ein Lauf, der an seiner Turn-Grenze stoppt und eine fortsetzbare Sitzung hält, setzt dieselbe Sitzung mit höherem Limit fort. Das Entry-Modell stellt vor einer großen, mehrdeutigen Anfrage bis zu vier begrenzte Fragen und hält bei Ausführen / Nur-Lesen / Abbrechen an; ein laufender Agent stellt dieselben strukturierten Fragen mitten im Lauf. Die Konsole fasst die Seitenflächen des Threads in einem Dock zusammen (unfertige Arbeit, referenzierte Dateien, eine abgerufene Seite, ein Nur-Lese-Seitenchat), gruppiert Modellkonten nach Verbindung und entdeckt sie auf dieser Maschine, lässt sich als benutzerweiter Dienst installieren, und `hooks` binden fünf Aufgabenkanten an Bedienerbefehle. Die Konfiguration gewinnt nur einen standardmäßig ausgeschalteten `hooks`-Abschnitt — keine Schema-Migration, kein neuer Wire-Frame. |
| **v0.1.3** — "Constellation" | Der Patch, der die Konsole lebendig und den Lauf am Leben hält: eine Konsole, die über einen schlafenden Laptop hinweg, hinter einem Reverse-Proxy oder auf einem beschäftigten Knoten offen bleibt, friert nicht mehr ein, und einem Lauf zuzusehen kostet nicht mehr als die Arbeit, die er leistet. Ein langer Agent-Lauf, der während des Nachdenkens nichts ausgibt, wird nicht mehr als hängend beendet, und das Gnadenfenster vor der ersten Ausgabe greift nun tatsächlich. Der Ereignisstrom verbindet sich selbst neu, und die Zeitleiste einer Aufgabe folgt einem Cursor statt sich neu herunterzuladen. Konfiguration und gespeicherte Daten bleiben kompatibel — eine rein additive Index-Migration (v65) — und der Draht gewinnt keinen Frame. |
| **v0.1.2** — "Constellation" | Der Patch, der einem Gespräch eine Politik und einer Aufgabe ihren eigenen Beleg gibt: fünf Berechtigungsmodi (automatisch, manuell, Bearbeitungen übernehmen, Plan, Umgehung) reisen mit dem Thread und jeder Aufgabenspezifikation, sodass die Ausführung dieselbe gewährte Autonomie anwendet — Plan gibt die Nur-Lese-Werkzeugfläche, manuell hält jede Änderung für eine Vordergrundantwort an, Umgehung erlaubt alles und wird weiterhin auditiert. `panda task add --accept` macht aus einer Erfolgsdefinition Prüfungen, die der Orchestrator selbst ausführt, mit Basis-vs-End-Vergleich, damit eine schon vorher rote Suite als solche benannt wird; die Ausführung lehnt fremd verfasste und irreversible Prüfungen ab. Die Konsole erhält dieselbe Sorgfalt: Arbeitsflächen-Panels lassen sich nicht mehr außer Sichtweite ziehen, die Aufgabenliste fügt ohne Umweg hinzu, und ein nicht installierter Agent ist nicht wählbar. Konfiguration und gespeicherte Daten bleiben kompatibel — eine automatische Migration (v64) legt die Vertragstabellen an — und der Draht gewinnt keinen Frame.Außerdem gruppiert es die Modellregistrierung nach Verbindung — ein Endpunkt und ein Schlüssel pro Konto — und gibt dem Autostart-Dienst einen nutzbaren PATH, damit ein beim Login gestarteter Daemon dieselben Agent-CLIs findet wie ein Terminal. |
| **v0.1.1** — "Constellation" | Der Patch, der die Nähte der reifen Linie schließt: der Entry-Client spricht OpenAI Responses und Google Gemini nativ, OpenCode Go / Console kommt zu den eingebauten Anbietern dazu, Kader und Knoten-Pin eines Threads erreichen das Terminal neben der Konsole (`/team`, `/node`, `panda ask --team/--node`, die To-do-Liste), das Dispatch-Budget folgt dem gewählten Team statt einer festen 3, schreibende Zugriffe über Prozessgrenzen hinweg sind hinter einer Dateisperre atomar, Adapter-Sonden wiederholen sich nicht und der Modell-Circuit-Breaker verlängert gestuft, und eine Aufgabe kann sich ein eigenes Arbeitsverzeichnis anheften. Sicherheitsseitig kann ein Projekt aus einer authentifizierten Anfrage nicht mehr ein Betrachter der ganzen Festplatte werden, `sandbox.mode: strict` verweigert die Ausführung ohne Backend, und die Konsole begrenzt Anfragekörper, Ereignisströme und Agenten-Sonden. Konfiguration und gespeicherte Daten bleiben unverändert — keine Schema-Migration, kein umbenannter Schlüssel — und der Draht bekommt keinen neuen Frame; die einzige Inkompatibilität ist die UDP-Datagramm-Ebene gegenüber einem 0.1.0-Knoten, aktualisiere ein Mesh gemeinsam. |
| **v0.1.0** — "Constellation" | Der erste stabile Schnitt der reifen Linie und der erste mit gehärteten Installern (Downgrade-Schutz auf jedem Pfad, geprüfte Release-Signatur): das Constellation-Funktionsset mit den Korrektheits- und Sicherheitskorrekturen des Release-Audits — Mehrhop-Artefaktabrufe über Relays, vom Modell gemeldete Fehler werden nicht mehr als erledigt verbucht, abgelehnte Arbeit fällt auf einen fähigen Ursprung zurück, Identitäts-Pinning im Hello, begrenzte Projektpaket-Admission, ein UDP-Ebenen-Crashfix, Lese-Verweigerung für Geheimnisse im strict-Modus und die Thread-/Skill-APIs der eigenständigen Konsole. Auf einer Mac → Relay → Cloud-Kette über WAN verifiziert, einschließlich eines 3-MiB-Projektbaums von Ende zu Ende — und seit dem ersten Schnitt: Diktat in der Konsole (`POST /api/voice/transcribe`), ein Modell pro Agent (`injection.agents`) und Gerätepanels im Arbeitsbereich. |
| **v0.0.12** (Vorschau) — "Constellation" | Die Flotte als ein Himmel gezeichnet und Agenten im Formationsflug: Tasks desselben Projekts laufen parallel über deklarierte Pfad-Scopes und isolierte Worktrees unter End-zu-End-Delegationsgrenzen; ein laufender Task nimmt eine eingereihte Notiz oder ein Live-Steer an, und ein durch Runden-Budget geparkter Task kann fortgesetzt werden statt nur angenommen oder abgelehnt. Die Web-Konsole konsolidiert sich zu einem einzigen Arbeitsplatz — Queue, Pläne und Projekte verschmelzen zur Control-Seite, eine Workspace-Seite zeichnet die gesamte Flotte als Live-Topologiekarte und schickt Turns direkt in den gewählten Thread, und eine Profilseite beantwortet, wer dieser Knoten ist und wie beschäftigt er war. Darunter: prozessübergreifende Ausführungs-Leases, Kontextüberlauf-Recovery, eine Token-Politik pro Modell über einen Katalog auf dem aktuellen Generationsstand, PowerShell-Completion, pprof auf dem Daemon — sowie ein Lebenszyklus-Zaun je Dispensations-Attempt, der abgelaufene Ausführungsgewalt neu routet, die Outbox-Zustellung über Linkflattern ordnet und verhindert, dass veraltete Urteile auf rotierte Versuche treffen |
| **v0.0.11** — "Rendezvous" | Das Mesh selbst enger ziehen: pro Verbindung ausgehandelte AEAD-Verschlüsselung im signierten Hello, Bluetooth-artiges `panda pair`, signierte Discovery-Beacons und stabile `k:<pub>`-Identitäten, harte Node-Pins, die ihr Ziel über Multi-Hop-Routen behalten, Outbox-Verwahrung, die Urteile über Linkabbrüche hinweg erneut zustellt, Daemon-Autoritätsarbitrage, 240-s-Silence-Watchdog, ausgehandelte Binär-Datenframes — und eine Teilmesh-Datenebene, die Kontext und Artefakte entlang der Delegationskette weiterreicht. Dieser Schnitt bringt außerdem das Computer-use-Paar (`hardware:screen_capture`, `hardware:gui_input`; POSIX- und Windows-`.ps1`-Treiber, nur unter einer echten GUI-Session beworben), abrufbare Task-Artefakte (`panda task artifact`, Konsolen-Vorschau) und eine mesh-only-Vertrauensregel für Bildschirminhalte, die den Bytes durch Sends, Pulls und Stufen-Eingabeübergaben folgt |
| **v0.0.10** — "Apoapsis" | Hinaus ins LAN und an den Edge: Discovery mit fingerprint-bestätigter Aufnahme und TOFU-Key-Pinning, Worktree-reisende delegierte Datei-Tasks, die Klärungs-Schleife, Aktor-Dispatch mit fünf Referenztreibern (inkl. seriellem MCU), der Pi-Adapter und ein Python-freier Generic-Executor — plus forkbare Sitzungsbäume, Auto-Kompaktierung, die `panda rpc`-Einbettungsoberfläche, Abo-OAuth, signierte Event-/Audit-Ketten, OS-level Sandbox und eine Steady-State-Perf-Runde. Relizenziert zu AGPL-3.0-or-later mit kommerzieller Doppellizenz |
| **v0.0.9** (stabil) — "Periapsis" | Hybrid-Transport/DTN-Architektur vollendet: latenzgewichtetes Mesh-Routing, DTN-Bundles auf der Leitung, Token-Budgets, Schattenkopien, Aktuator-Pfad, UDP-Datagramm-Ebene mit mesh-koordiniertem NAT-Hole-Punching, verschlüsselte Payloads, Kontaktpläne, Ed25519-Knotenidentität, Lite-Build — plus gemerkte Genehmigungen, Execution-Attribution, ein Web-Sidebar-Node-Chip und Alltags-CLI-Politur |
| **v0.0.8** (stabile Basis) | Multi-Agenten-Orchestrierung auf einer Maschine, voll nutzbar: Absichtsklassifikation, Dispatch, Überwachungsschleife, Failover, gestufte Freigabe, Richtlinien für Prompt-Sprachen |

---

## 🗺️ Fahrplan

Wohin es als Nächstes geht. Die `v0.0.x`-Kernel-Spur ist abgeschlossen und bleibt hier als Kontext.

| Version | Thema |
|---|---|
| **v0.0.x** — der Kernel | **Den Kernel polieren, bis jede ausgelieferte Funktion bewiesen ist.** Die Experimental-Spuren reifen durch echte Flotten-Validierung zu stabil — LAN-Discovery mit Fingerprint-Aufnahme, Pairing + Sitzungs-AEAD, Trust-Zonen, das Task-Nachrichtenbrett, Session-Bäume/RPC/OAuth, Worktree-reisende Delegation, die Klärungs-Schleife, Aktor-Treiber, Computer-Use und der Spracheingang — plus erstes echtes Zünden der Referenztreiber; Stabilität, Performance und Randfall-Feinschliff durchgehend |
| **v0.1.x** · Aufgabenübergabe | **Die Aufgabe bleibt dieselbe, auch wenn sich der Ausführungsort ändert.** Vorrang haben die passende Zuweisung, sichere Wiederaufnahme und Rückgabe mit Prüfnachweisen und offenen Punkten. Desktop- und Mesh-Verbesserungen unterstützen diesen Ablauf. |
| **v0.2.x** — Selbstevolution | **OpenPanda iteriert über sich selbst.** Selbstmodifikation landet als agenten-erzeugte Patch-Sets durch eine Build → Gate → Human-Merge-Pipeline, die mit dem signierten Release-Kanal koexistiert; knoten-signierte Self-Builds werden zur dritten Provenienz-Klasse unter den Trust-Zonen; `self_evolution.mode` (off → propose → auto) mit dem letzten signierten Release als permanentem Fallback — das vollständige Agenten-Selbstevolutions-Paradigma |

---

## 🔭 Vision

Wir glauben, dass AGI nicht allein als monolithisches Gehirn in einem einzigen Cloud-Rechenzentrum entsteht, sondern in der Zusammenarbeit heterogener Knoten auf den Geräten, die Menschen selbst betreiben. Heute konzentriert sich OpenPanda auf diesen verlässlichen lokalen Ausführungs- und Prüfkreislauf im Entwickleralltag. Satelliten im tiefen Raum und unterbrochene Netze (DTN) zeigen dasselbe Koordinationsproblem im Extrem: unterschiedliche Fähigkeiten, zeitweilig getrennte Verbindungen. Das bleibt eine langfristige Vision — kein unterstützter Einsatz und kein Nachweis einer Ausführung im Orbit.

---

## 📚 Dokumentation

Die Dokumentation liegt unter [`docs/`](docs/README.md): [Projektstatus](docs/status.md) (was verifiziert vs. nur gebaut ist), die [Installationsanleitung](docs/install.md), das [FAQ](docs/faq.md), die [Bus-Protokoll](docs/protocol.md)-Referenz und der [Leitfaden zur Agent-Ausführung](docs/agent-execution.md) (Modellwahl, Nebenläufigkeit, Hot Reload). Installation, FAQ, Status und Protokoll haben eine englische Fassung, der Ausführungsleitfaden alle fünf. Das Repository enthält außerdem die Policy- und Rechtstexte, den Lizenzvermerk, die Arbeitsnotizen für KI-Agenten (`CLAUDE.md` / `AGENTS.md`); historische Designentwürfe und Testprotokolle liegen außerhalb.

---

## 🤝 Mitwirken

Wir freuen uns über Beiträge aus der Community! Bitte beachte [CONTRIBUTING.de.md](CONTRIBUTING.de.md), [SECURITY.de.md](SECURITY.de.md) (maßgeblich ist die chinesische [SECURITY.md](SECURITY.md)) und [CODE_OF_CONDUCT.de.md](CODE_OF_CONDUCT.de.md), und führe `make gate` lokal aus. Nichttriviale Beiträge setzen die Zustimmung zum [CLA](CLA.de.md) voraus; Tippfehler-/Doku-Fixes und Änderungen unter `adapters/` sind ausgenommen.

---

## 📄 Lizenz

OpenPanda wird unter dualem Lizenzmodell bereitgestellt:

- **Community** — [GNU Affero General Public License v3.0 oder später](LICENSE) (AGPL-3.0-or-later)
- **Kommerziell** — proprietäre Lizenz für Closed-Source-Einbettung oder gehostete Angebote; siehe [COMMERCIAL.de.md](COMMERCIAL.de.md)

Vor der Lizenzänderung veröffentlichte Versionen bleiben unter der MIT-Lizenz verfügbar.

Die Nutzung von OpenPanda unterliegt den [Nutzungsbedingungen und dem Haftungsausschluss](TERMS.de.md) ([English](TERMS.md)).
