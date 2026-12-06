# Sicherheit

Sprachen: 简体中文（为准）[SECURITY.md](SECURITY.md) · [English](SECURITY.en.md) · [日本語](SECURITY.ja.md) · [Español](SECURITY.es.md) · Deutsch

*Deutsche Übersetzung von [SECURITY.md](SECURITY.md); bei Abweichungen gilt die chinesische Fassung.*

OpenPanda ist ein P2P-Aufgaben-Orchestrierungskern, der auf Ihren eigenen
Geräten läuft. Dieses Dokument erklärt sein Vertrauensmodell, die
roten Linien beim Deployment und den Meldeweg für Sicherheitslücken.
**Lesen Sie dies, bevor Sie irgendeinen Knoten an ein Netzwerk anschließen.**

## Vertrauensmodell

- **Ein einzelnes gemeinsames Geheimnis schützt das gesamte Netzwerk
  (P2-8, teilweise entschärft).** Die einzige Mitgliedschaftskennung auf
  dem Inter-Knoten-Bus ist `shared_secret` (`OPENPANDA_SHARED_SECRET`).
  Die `hello`-Identitätssignatur ist `HMAC-SHA256(secret, nodeID + ":" +
  ts + ":" + nonce)` und bindet einen Zeitstempel sowie eine Nonce je
  Wählvorgang, um Replay einzuschränken (siehe
  [`docs/protocol.md`](docs/protocol.md)). Darüber hinaus hält jeder
  Knoten einen persistenten Ed25519-Identitätsschlüssel: Tier-2-
  (irreversible) Zustimmung reist mit der Aufgabe als
  `Ed25519(taskID, authorized, ts, ConsentDigest)`-Signatur, und die
  ausführende Seite prüft sie gegen den öffentlichen Schlüssel des
  Ursprungsknotens, wie er in ihrem Verzeichnis verzeichnet ist
  (`internal/core/nodekey.go`); abgestreifte oder manipulierte
  Signaturen werden schlicht abgelehnt. `panda nodes verify` pinnt
  Knoten-Fingerprints manuell, und ein umschlüsseltes hello eines
  gepinnten Knotens wird verweigert. **Zustimmungsprüfung:** Unvollständige
  Signaturen, unbekannte Ursprungsschlüssel und fehlgeschlagene Schlüsselabfragen
  verwerfen die entfernte Zustimmung. Aufgaben können weiterhin empfangen werden;
  riskante Operationen unterliegen der lokalen Freigaberichtlinie des ausführenden
  Knotens. Unsignierte Zustimmung älterer Knoten wird ebenfalls nicht übernommen.
  Bei mehreren Hops muss der ausführende Knoten zuerst den öffentlichen Schlüssel
  des Ursprungs speichern, um dessen Zustimmung zu prüfen und zu übernehmen.
  **Verbleibende Grenze:** Ungepinnte Identitäten werden weiterhin beim Erstkontakt
  vertraut (TOFU), und das Mitgliedschaftsgeheimnis bleibt netzwerkweit geteilt.
  Verwenden Sie die Standard-Vertrauensstufe `mesh` nur für vollständig vertraute
  Geräte und prüfen Sie Knoten-Fingerprints manuell.
- **OS-Aufgaben-Sandbox.** `sandbox.mode: off` filtert die Umgebung und setzt
  das Arbeitsverzeichnis, ohne OS-Isolation. `standard` und `strict` benötigen
  ein verfügbares Backend (seatbelt unter macOS, bubblewrap unter Linux,
  natives AppContainer unter Windows 10+). Fehlt es oder lässt sich die Richtlinie
  nicht sicher einrichten, wird der Aufgabenstart ohne automatische Herabstufung
  verweigert. Jeder Windows-Lauf erhält einen neuen `WRITE_RESTRICTED`-Token und
  eine eigene SID: Schreibzugriffe bleiben auf das Aufgabenverzeichnis und
  ausdrücklich erlaubte Pfade begrenzt, auch wenn öffentliche AppContainer-ACLs
  andernorts Schreiben erlauben. `strict` entfernt zusätzlich die Lesefreigabe
  dieses Pakets und schützt die DACL-Vererbung an gesperrten Lesewurzeln.
  Öffentliche AppContainer-/Capability-Leserechte, nicht unterstützte ACLs oder
  verschachtelte Reparse Points führen zur Ablehnung, statt gemeinsame Rechte
  anderer Anwendungen zu entziehen. Details zu temporären Freigaben, Toolchains,
  Hardlinks, Loopback, fixierten Pfaden und Wiederherstellung stehen in den
  [Windows-Sandbox-Hinweisen](docs/windows-sandbox.en.md) (Englisch).
  Nur die ausdrückliche Wahl von `off` erlaubt die Ausführung ohne OS-Isolation.
  Nicht jede Windows-Laufzeit ist kompatibel: Der Zugriff von Python 3.14 auf das System-Kryptogerät wurde im Test verweigert. DLL-Initialisierungsfehler werden erklärt; die Isolation bleibt aktiv, ohne ungeschützten Wiederholungsversuch.
- **Grenze der Transportverschlüsselung.** Seit v0.0.11 rüstet die
  Verbindung direkt nach dem Handshake eine AES-256-GCM-Verbindung je
  Verbindung auf, wenn beide Peers die Fähigkeit `sessaead` in `hello`
  anbieten und ein gemeinsames Geheimnis existiert — der Schlüssel wird
  per HKDF aus dem gemeinsamen Geheimnis und beiden hello-Nonces
  abgeleitet, an beide Identitäten gebunden und pro Wählvorgang frisch;
  jeder Anwendungsframe reist ab dann versiegelt, sodass ein
  On-Path-Beobachter die Aufgabenebene weder lesen noch Frames
  einschleusen kann. Nur Verbindungen, die keine Sitzungsverschlüsselung
  aushandeln, unterliegen dem Klartext-Gate (nach dem Handshake
  bewertet, `cleartextOK`): `ws://`-Wählvorgänge sind nur zu Loopback /
  Tailscale (100.64.0.0/10, `fd7a:115e:a214::/48`, `*.ts.net`) oder zu
  in `network.allow_cleartext_for` aufgeführten Bereichen/Hosts erlaubt —
  alle anderen Ziele müssen `wss://` (TLS an einem Reverse-Proxy
  terminiert), `punch:`-Peers (die UDP-Ebene) oder ausdrücklich durch
  `network.allow_cleartext` abgedeckt sein; eingehender Klartext wird am
  selben Maßstab an der Quell-IP beurteilt. Die UDP-Datagramm-Ebene ist
  Ende-zu-Ende in AES-256-GCM gehüllt (Schlüssel vom gemeinsamen
  Geheimnis domain-getrennt); DTN-Bundle-v2+-Nutzlasten sind ebenfalls
  AES-256-GCM-verschlüsselt und -signiert, und manipulierte Bundles
  werden nie zugestellt. **Klartext-Verbindungen sind nur auf Pfaden
  erlaubt, die darunter bereits verschlüsselt sind (Loopback /
  WireGuard / Tailscale / TLS-Proxy), oder auf solchen, die nach dem
  Handshake selbst `sessaead` aufgerüstet haben.**
- **Die Audit-Kette ist signiert, aber in der Datenbank verankert.**
  `task_events` und `audit_log` tragen Ed25519-Signaturen je Zeile über
  die Hash-Kette (P2-9); die Verifikation bindet an den öffentlichen
  Schlüssel des lokalen Knotens (Neu-Signieren nach Umschlüsselung wird
  abgelehnt), und eine signierte Kette darf nicht auf unsignierte Zeilen
  zurückfallen (Anti-Kürzung). Doch der Signatur-Anker liegt in der
  Datenbank selbst: **ein unsignierter Historien-Präfix ist von einem
  vollständig neu geschriebenen nicht zu unterscheiden**. Eine weitere
  Härtung erfordert externe Attestierung (Export/Beglaubigung des
  Kettenkopfes) und bleibt auf der Roadmap.
- **Selbst-Update prüft eine detached Ed25519-Signatur.** Seit
  v0.0.11-preview liefert der offizielle Kanal `checksums.txt.sig` — eine
  detached Signatur über `checksums.txt`. Der offizielle Release-
  Public-Key ist in jede Binärdatei einkompiliert
  (`internal/version.ReleasePubKey`-Quellstandard; die Release-
  Verpackung kann ihn per ldflags rotieren), sodass gefälschte
  Prüfsummen, die denselben Kanal wie das Archiv reisen, schlicht
  abgelehnt werden:

  `a84a556bd45ee7743437d7b9b0c4f6e0df34c496f639b5a045d5de484f128560`

  Ältere Builds ohne eingebrannten Schlüssel (selbst kompilierte
  Artefakte vor v0.0.11-preview) verweigern Updates standardmäßig:
  setzen Sie `OPENPANDA_UPDATE_PUBKEY=<den obigen Schlüssel>` für ein
  verifiziertes Upgrade auf den signierten Kanal, oder ausdrücklich
  `OPENPANDA_UPDATE_UNSIGNED=1`, um einmalig auf reine Prüfsummen
  zurückzufallen (Hashes und Archive reisen denselben Kanal — ein
  Notausgang, kein Zustand). `OPENPANDA_UPDATE_REPO` richtet Updates auf
  einen selbst gehosteten Kanal; kombinieren Sie es mit
  `OPENPANDA_UPDATE_PUBKEY` auf den eigenen Schlüssel dieses Kanals.
- **Skill-URL-Installationen sind egress-beschränkt.** `panda skill
  install <url>` und die entsprechenden Panel-/MCP-Pfade erlauben nur
  https (Loopback ausgenommen) und lehnen Loopback-, private,
  Link-Local- und andere reservierte Adressen zur Wählzeit ab — so kann
  ein Knoten nicht zum Sprungbrett für Intranet-Scans gemacht werden.
  Ein über `skills.hub_url` konfigurierter privater Hub ist ausgenommen —
  das ist die eigene Deployment-Entscheidung der Administration.

Konsequenz: **standardmäßig gleiches, volles Vertrauen — jeder Knoten
zählt als `mesh`-Tier, und ein kompromittierter Knoten kompromittiert das
gesamte Mesh.** Erweitern Sie das Mesh nicht um Maschinen, die Sie nicht
vollständig kontrollieren. Seit v0.0.11 können Sie auf die Identität
eines Peers eine Vertrauensstufe je Peer pinnen (`network.peers[].trust`
/ `panda nodes trust`, experimentell): `guarded` begrenzt, was an diesen
Peer delegiert werden darf, und lässt von ihm ausgehende Arbeit unter
`network.trust.accept.guarded` zu, während `open`-Peers nur im Verzeichnis
stehen und keine Push-Delegationen austauschen. Eine Vertrauensstufe ist
eine lokale, einseitige Festlegung — sie verengt Ihre Exposition gegenüber
einem Peer, ändert aber nicht die zugrunde liegende Tatsache, dass der
Besitz des gemeinsamen Geheimnisses Mitgliedschaft bedeutet.
Bildschirmaufnahme-Aufgaben und ihre Ausgabearfakte tragen einen noch
strengeren Standard: Anzeigeinhalte bewegen sich nur über Mesh-
Verbindungen (`send.guarded.screen` ist die explizite Ausnahme desselben
Eigentümers) — der Ausführer prägt `screen_output` beim Claim, wenn er
einen `screen_sensing`-Aktuator auflöst, die Markierung reist auf
`task_result`, sodass jeder Delegator-Hop seine eigene Zeile neu prägt,
und die artefaktausliefernde Seite gibt solche Ausgaben nur an Mesh-Peers
frei, Teilnahme und signierte Grants ungeachtet; eine Vertrauensstufen-
Herabstufung unterbricht eine laufende Übertragung sofort, statt die TTL
des Autorisierungs-Caches abzuwarten.

Lifecycle-Hooks sind eine optionale lokale Erweiterung: standardmäßig aus; das Kind erbt eine freigegebene Umgebung ohne Modell-Anmeldedaten oder Peer-Token; der Befehl wird zuerst bewertet, ein Tier-2-Befehl wird ohne `hooks.allow_tier2` abgelehnt, und jeder Lauf schreibt eine Audit-Zeile. Aufgabenwerte erreichen den Befehl nur über `PANDA_HOOK_*`-Umgebungsvariablen — Platzhalter wie `{title}` werden zu Variablenverweisen, nicht zu wörtlichem Text — und unter Windows über die verzögerte Expansion von `cmd /V:ON` übergeben, sodass ein Wert nie in den Befehls-Parser gelangt.

## Integritätsverifikation

`panda audit verify` (oder `GET /api/audit` des Panels) verifiziert die
Hash-Kette und die Ed25519-Signaturen der globalen Audit-Kette; `panda
audit verify --task <id>` verifiziert die Ereigniskette einer einzelnen
Aufgabe. Beide binden an den öffentlichen Schlüssel des lokalen Knotens,
und fehlende Signaturen (innerhalb einer signierten Kette), abgestreifte
Signaturen oder Neu-Signieren unter einem neuen Schlüssel werden alle als
Fehler gemeldet.

## Rote Linien beim Deployment

Bis schlüsselbasierte Verteilung je Knoten / verifizierbare Aufnahme
landet (eine Änderung des Vertrauensmodells, kein Patch), ist Folgendes
verbindlich:

1. **Nur über verschlüsselte Overlays verbinden.** Knoten über Tailscale /
   WireGuard o. ä. verbinden; `listen_addr` an das Overlay-Interface
   binden; **den Bus-Port niemals auf das öffentliche Internet oder ein
   nicht vertrautes LAN exponieren**. Die `sessaead`-Sitzungschiffre gibt
   Verbindungen in einem vertrauten LAN eine Vertraulichkeitsbasis,
   authentifiziert aber nur das gemeinsame Geheimnis — sie stoppt keine
   aktiven Angriffe durch einen Geheimnisinhaber, sodass die
   Angriffsfläche ohnehin minimal bleibt. Muss eine Verbindung das
   öffentliche Internet queren, terminieren Sie TLS an einem
   Reverse-Proxy und schreiben Sie den Peer als `wss://host:port`.
2. **Geheimnisse nur über Umgebungsvariablen.** `shared_secret`
   ausschließlich über `OPENPANDA_SHARED_SECRET` bereitstellen; niemals
   in `config.yaml` schreiben oder in ein Repository committen.
   Erzeugungsbeispiel: `openssl rand -hex 32`.
3. **Keine tier-2-Fähigkeiten für unbekannte Gegenstellen.** Irreversible
   (tier-2-) Fähigkeiten in `capabilities.yaml` nur Knoten gewähren, denen
   Sie vollständig vertrauen.
4. **Das Panel auf Loopback halten.** Konsole/Panel (`panel_addr`) nur an
   `127.0.0.1` binden; bei einem Nicht-Loopback-Bind ohne `panel_token`
   wird ein einmaliges temporäres Token mit lauter Warnung erzeugt —
   `/api/*` läuft nie ungeschützt, aber ein Token über Klartext-HTTP kann
   auf der Strecke mitgeschnitten werden; konfigurieren Sie für langfristige
   externe Exposition ein stabiles Token oder einen TLS-Reverse-Proxy.
   Auto-Login-URLs mit dem Token nicht in Chat- oder Ticket-Systeme
   einfügen.
5. **Eine Neuinstallation ist aus ihrem LAN erreichbar; die Grenze ist das
   Secret, nicht der Port.** `network.exposure_mode` ist standardmäßig `lan`:
   Der Bus bindet `0.0.0.0:7836`, die UDP-Datenebene folgt ihm auf allen
   Schnittstellen, die LAN-Discovery lauscht auf `:7837` — Geräte im selben
   Netz können den Knoten ohne Konfiguration finden und koppeln —, und die
   Konsole bleibt auf `127.0.0.1`. Ein Daemon erzeugt beim ersten Start ein
   `shared_secret` und schreibt es nach `config.yaml`, sodass der Listener
   immer startet; ein leeres Secret hält den Knoten nicht lokal. Ein
   unbekanntes Gerät kann den Port öffnen, die Existenz des Knotens
   feststellen und seine Discovery-Beacons lesen (Knoten-ID, Adresse, Version,
   öffentlicher Schlüssel — nie ein Zugangsmittel), passiert aber nicht die
   HMAC-Mitgliedsprüfung und kann keine Tasks einreichen. Wer das Secret
   besitzt, ist Mitglied, und die Standard-Vertrauensstufe `mesh` akzeptiert
   Delegationen automatisch (gleichbedeutend mit Fernausführung). Um einen
   Knoten ganz für sich zu behalten, setzen Sie `loopback`: Bus, Konsole und
   UDP-Ebene zurück auf `127.0.0.1`, Discovery aus. Bestehende Konfigurationen
   werden nicht umgeschrieben: Der `loopback`, den `panda init` für 0.1.5–0.1.7
   geschrieben hat, bleibt `loopback`, und eine vor 0.1.5 geschriebene
   Konfiguration mit eigenen Bindings gilt als `legacy` und behält sie.

## Einsatz auf einem Host mit öffentlicher IP

`network.exposure_mode` ist der einzige Schalter dafür, wer diese Maschine
erreichen kann: `loopback` (alles auf Loopback, Discovery aus), `lan`
(Standard für Neuinstallationen — Bus im privaten Netz erreichbar, Discovery
ein, Konsole auf Loopback), `public` (über eine öffentliche Schnittstelle
erreichbar; verlangt ein stabiles `shared_secret` und `panel_token`, schaltet
Discovery ab und lehnt Klartext-Dials ab) und `legacy` (behält die Bindings
von vor 0.1.5 unverändert). Beim Laden werden
`listen_addr` / `panel_addr` / `udp_listen` / `discovery_*` daraus abgeleitet,
sodass `panda doctor` die tatsächlich gebundenen Adressen meldet.

`panel_addr` ist standardmäßig `127.0.0.1:7840`, die Konsole geht also nicht
nach außen. `--lan` und `panda service install --lan` binden sie ebenfalls an
`0.0.0.0`; dort schützt nur ein Bearer-Token über Klartext-HTTP, und Token wie
Task-Inhalte sind auf dem Weg mitlesbar — nicht direkt im Internet verwenden.

Reihenfolge der Härtung:

1. **`exposure_mode` setzen, dann das Binding verengen.** Auf einem Cloud-Host
   `public` (oder `lan` plus Overlay-Adresse); `network.listen_addr` auf das
   Overlay-Interface (Tailscale / WireGuard) zeigen lassen; `udp_listen` und
   `discovery_addr` auf `off`, `discovery_auto_dial` auf `false`. Mit
   `ss -lntup | grep panda` prüfen.
2. **Die Security Group nur das Overlay zulassen.** 7836 / 7837 / 7840 und die
   dynamischen Preview-Ports niemals für `0.0.0.0/0` öffnen.
3. **Konsole hinter einen TLS-Reverse-Proxy.** `panel_addr` auf `127.0.0.1`
   lassen, TLS an nginx / Caddy terminieren, Peers über das Internet als
   `wss://host:port` schreiben, nie `ws://`.
4. **Zugangsdaten und Admission.** `shared_secret` nur über
   `OPENPANDA_SHARED_SECRET` injizieren, ein stabiles `panel_token` per
   Umgebung setzen und in `panda pair` den kurzen Code von Hand bestätigen —
   nicht mit `--yes` überspringen.
5. **Vertrauensstufe anziehen.** Für Peers über das Internet `guarded` /
   `open` konfigurieren; das Standard-`mesh` nimmt Delegationen automatisch an.
   Die Stufe verschärft nur die Policy, sie ersetzt das Secret nicht.

Die vollständige Liste steht in `SECURITY.en.md` ("Public-host deployment")
und `docs/install.en.md`.

## Sicherheitslücken melden

Öffnen Sie keine öffentlichen Issues für Schwächen in
Transport-Authentifizierung, dem Berechtigungsstufen-Modell oder der
Secret-Redaction-Schicht. Melden Sie sie **privat** an den Maintainer
(siehe den Sicherheitskontakt in den Repository-Einstellungen), mit
Reproduktionsschritten. Siehe „Reporting security issues" in
[CONTRIBUTING.md](CONTRIBUTING.md).
