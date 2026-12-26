# Installing OpenPanda

English translation of [install.md](install.md)（中文版为准）· English

All three paths give the **same experience** on macOS / Linux / Windows:
a single `panda` executable + agent adapters (`adapters/*.py`) + the
reference actuator drivers (`drivers/panda-*`), installed into the user
directory with no root required.

| Platform | Method                        |
| -------- | ----------------------------- |
| macOS    | `curl … \| sh`, Homebrew, or `.dmg` (`.app` bundle) |
| Linux    | `curl … \| sh`                |
| Windows  | PowerShell one-liner or Inno Setup installer (`.exe`) |

The installer does five things: **download** the release archive for
your platform/architecture → **SHA-256 verify** → **verify the release
signature** (`checksums.txt.sig`, where the local openssl can do
Ed25519) → **unpack into the prefix directory** → **symlink / add to
PATH**; then (interactively) asks whether to **register a boot-time
auto-start service**.

## 1. macOS / Linux one-line install

```bash
curl -fsSL https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.sh | sh
```

Equivalent explicit invocations:

```bash
sh scripts/install.sh --version 0.2.1           # install a specific version (default `latest` = newest stable; pre-releases must be pinned)
sh scripts/install.sh --prefix /opt/openpanda  # custom install directory
sh scripts/install.sh --lite                   # lite build: no embedded Web console/TUI (Linux only)
sh scripts/install.sh --yes                    # also register auto-start (no prompt)
sh scripts/install.sh --no-service             # do not touch auto-start
sh scripts/install.sh --force                  # force a version older than the data directory's schema
```

The target release is `0.2.1` (Cynosure); the previous stable, `0.2.0`, is still installable by naming it (`--version 0.2.0`), as is any pre-release — `latest` only ever resolves the newest stable.

Default prefix (aligned with Go's XDG/user-directory convention):

```
${XDG_DATA_HOME:-~/.local/share}/openpanda/
├── bin/panda            # the real binary
├── adapters/*.py        # agent adapters (required for daemon-delegated tasks)
├── drivers/panda-*      # reference actuator drivers (servo/mic/camera/serial/screen/GUI input)
├── extensions/voice/    # voice extension scripts (stt.py / tts.py / wake.py)
├── config.example.yaml
└── capabilities.example-*.yaml
```

`~/.local/bin/panda` is a symlink to the real binary. If the current
shell's PATH does not yet contain `~/.local/bin`, the script — like
`panda install` — appends a marked `export PATH` block to the shell
startup file (`~/.zshrc`, `~/.bashrc`, etc.; with no rc file at all it
creates `~/.profile`), which takes effect in newly opened terminals;
`panda uninstall` removes exactly this marked block.

### Downgrade protection and release signatures

**Downgrade protection.** When a binary's migration ceiling is below the
data directory's `user_version`, it dies at startup (`schema version N is
newer than this binary's highest migration`) and strands the data. The
installer therefore compares, **after unpacking and before touching the
prefix**, the staged binary's `panda version --json` (`schema` = the
migration ceiling it supports, `db_schema` = the current data
directory's version) and refuses anything older; `--force` (or
`OPENPANDA_FORCE=1`) is for a deliberate downgrade. `panda install` and
`panda update apply` carry the same guard.

**Release signatures.** `checksums.txt` is downloaded from the same
origin as the archive, so SHA-256 catches transport damage but not a
pair of substituted files. The trust root is the Ed25519 signature
`checksums.txt.sig` — the self-updater (`panda update apply`) verifies
it unconditionally before swapping a binary. The installer verifies the
same signature whenever the local openssl supports Ed25519 (`pkeyutl
-rawin`, OpenSSL ≥ 1.1.1) and aborts on a mismatch; stock macOS ships
LibreSSL 3.3, which cannot, and degrades to an explicit warning (SHA-256
has still passed). `OPENPANDA_REQUIRE_SIG=1` makes "cannot verify" a
failure too; `OPENPANDA_SKIP_SIG=1` opts out. Windows' `install.ps1`
cannot verify signatures (.NET / PowerShell 5.1 ship no Ed25519) and
does SHA-256 only.

### Installing and updating from a restricted network

Reaching `api.github.com` does not mean reaching the release assets: GitHub
redirects `releases/download/…` to `release-assets.githubusercontent.com`, a
host that is unreachable on some networks. The result is an install that can
see a new version and then fail while downloading it. The two tools fail
differently, and are unblocked differently.

- **The self-updater** reports `fetch checksums: … net/http: TLS handshake
  timeout`. Point the download at a mirror with `OPENPANDA_UPDATE_BASE` — the
  value is the full URL up to and including the version directory:

  ```powershell
  $env:OPENPANDA_UPDATE_BASE = "https://<mirror>/Xustalis/OpenPanda/releases/download/v0.2.1"
  panda upgrade
  ```

  `OPENPANDA_RELEASE_BASE`, which the installers already read, is the same
  knob under a different name — set one and both the installer and the updater
  use it. A proxy works too, with one catch: Go's `ProxyFromEnvironment` reads
  only the `HTTP_PROXY`/`HTTPS_PROXY` environment variables, never the Windows
  "Internet Options" system proxy, so a tool left in system-proxy mode (the
  Clash default) is invisible to `panda`.

- **The Windows installer** reports `curl: (35) schannel: … CRYPT_E_NO_REVOCATION_CHECK (0x80092012)`.
  That is curl using the Schannel backend and failing to reach a certificate
  revocation endpoint (CRL/OCSP) — not a bad certificate. The script adds
  `--ssl-no-revoke` by itself when the local curl supports it, and falls back
  to the .NET HTTP stack after that (whose body reads are bounded too). To
  check the link by hand:

  ```powershell
  curl.exe -sS --ssl-no-revoke -o NUL -w "%{http_code}`n" https://api.github.com/repos/Xustalis/OpenPanda/releases/latest
  ```

- **The Windows installer stops at `Installing …` and never returns.** That
  line is followed by the archive download, which GitHub redirects to
  `release-assets.githubusercontent.com`. On a network where that host is
  blocked, the connection opens but no bytes arrive, and curl has no timeout
  of its own to give up on. The script bounds every download: under 1 KB/s
  for 60 s aborts a stalled archive transfer, with a 300 s cap on the whole
  attempt (45 s for the API call); the .NET fallback has a read timeout that
  covers the response body too. curl deliberately does not retry timeouts —
  a retry restarts the entire transfer with a fresh timer, which used to
  multiply the wait — and prints the mapped cause instead of hanging. It
  also hands curl the Windows "Internet Options" system proxy: curl reads
  only `HTTP_PROXY`/`HTTPS_PROXY` from the environment, so `irm` fetching
  this script while the download connects direct is a split you will see on
  such hosts. The proxy's `ProxyOverride` bypass list is honoured (loopback
  included), so a local mirror set through `OPENPANDA_RELEASE_BASE` stays
  direct. A proxy in the environment still takes precedence; a PAC-only
  setup falls through to the .NET stack, which understands PAC.

A mirror only changes the transport, not the trust: `checksums.txt`, the
Ed25519 signature and the archive still have to agree with one another.

### Lite builds: Raspberry Pi and pure-CLI devices

```bash
sh scripts/install.sh --lite                  # linux-amd64/arm64/armv7
```

The lite package (`panda-<ver>-lite-linux-<arch>.tar.gz`) drops the
embedded Web console and the Bubble Tea TUI while keeping the daemon,
mesh, DTN, queue, and `panda ask`/`repl` (the classic line interface) —
a smaller binary with no frontend dependency chain, suited to Raspberry
Pi, old-school armv7 (32-bit ARM has only this target), and CLI machines
that cannot run or do not need the Web UI. Running `panda web` on a lite
node shows a notice page; any full build node on the network can serve
the management UI. The source-build equivalents are `make build-lite`
and `build-lite-linux-{amd64,arm64,armv7}`.

## 2. macOS Homebrew

```bash
brew install Xustalis/openpanda/openpanda
```

The formula `deploy/homebrew/openpanda.rb` pulls the binary and adapters
from the GitHub Release and adapts to Apple Silicon (arm64) and Intel
(amd64).

Desktop installer: macOS also ships an `OpenPanda.app` bundle and `.dmg`
(built by `scripts/build-macos-app.sh`; ad-hoc signed when release signing and
notarization credentials are not configured).

## 3. Windows one-line install

In **PowerShell (5.1+)**:

```powershell
Set-ExecutionPolicy -Scope Process Bypass
irm https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.ps1 | iex
```

Or download first and run:

```powershell
powershell -ExecutionPolicy Bypass -File .\install.ps1 -Version 0.2.1 -Yes
powershell -ExecutionPolicy Bypass -File .\install.ps1 -Force    # deliberate downgrade (skips the schema guard)
```

Installs to `%LOCALAPPDATA%\OpenPanda\` and adds `bin` to the **user
PATH** (persistent). When run interactively it asks whether to register
a **logon scheduled task** (`schtasks /SC ONLOGON`) running
`panda daemon` in the background. Its switches mirror `install.sh`
option for option: `-Version` / `-Prefix` / `-Yes` / `-NoService` /
`-Force`, with the same `OPENPANDA_*` environment variables.

Desktop installer: Windows also ships an Inno Setup installer
(`deploy/windows/openpanda.iss`, built by `scripts/build-windows-installer.ps1`,
bundling `panda.exe`, `adapters/`, `drivers/` and `extensions/`; unsigned when
signing credentials are not configured).

## 4. From source / Go

```bash
# Source build (Go 1.26.12+, Node.js/npm and Python 3)
make web              # generate the current Web console
make build            # → bin/panda, embedding that console

# Install this checkout to local PATH (builds Web, then Go automatically)
make install-local    # ~/.local/bin/panda + adapters, voice helpers and drivers
```

Installation uses atomic renames and preserves personal config/data; an existing release prefix keeps its PATH symlink. It does not edit shell startup files or restart processes. If needed, run `export PATH="$HOME/.local/bin:$PATH"`. The version number alone cannot distinguish two source builds; verify the installed bytes and restart an existing daemon when idle. See the [v0.2.1 test and release checklist](release-v0.2.1.en.md).

## After install

```bash
panda init      # interactively generate config.yaml and the capability card
panda repl      # enter the interactive command line
panda web       # open the embedded Web console (loopback listener, auto login)
panda service install   # register the console as a user service (survives logout/reboot)
panda doctor    # self-check: binary / PATH / config / adapters / agents ready
panda doctor --fix   # also repair what can be repaired: PATH persistence, shared_secret, legacy exposure, task retention, adapters
```

> Opening `panda web` for the first time launches the interactive living-agent onboarding studio: it perceives your local OS, architecture, active model and installed Agent CLIs, and updates a live configuration blueprint (approval, sandbox, autonomy tempo and theme) through streaming dialogue before entering the console.

> `panda service` manages the **console** service (`com.openpanda.web` on
> macOS, `openpanda-web.service` on Linux, `OpenPandaWeb` on Windows). The
> daemon's own auto-start unit is still registered by the installer; both can
> coexist — when the daemon holds the identity lock the console becomes a
> borrowed engine instead of claiming the node.

> The auto-start service launches `panda daemon` (without
> `--config`/`--card`): the daemon discovers configuration the same way
> interactive runs do — the `OPENPANDA_CONFIG_PATH` environment variable
> → the per-user config (macOS `~/Library/Application
> Support/openpanda/config.yaml`, Linux `~/.config/openpanda/config.yaml`,
> i.e. where `panda init` writes) → `/etc/openpanda/config.yaml`; the
> capability card is looked up next to the working directory and the
> config. So run `panda init` first, otherwise the daemon starts with
> default config and no capability card (and cannot execute tasks).

> A new node is reachable from its LAN by default (`network.exposure_mode:
> lan`): the bus listens on every interface, so devices on the same network
> show up under "Add a device" in the workspace, ready to pair, while the web
> console stays on this machine. On the first run the macOS / Windows firewall
> asks whether panda may accept incoming connections — choose Allow, or other
> devices can see this node but cannot connect to it. A config generated by
> 0.1.5–0.1.7 says `loopback`: to make such a node reachable, change
> `exposure_mode` to `lan` in `config.yaml` and restart (and to keep a node to
> its own machine, change it to `loopback`). On a host with a public IP read
> "Deployment on a cloud host / public IP" below.

## Auto-start: manual control

- **macOS** (LaunchAgent, user-level, no sudo):

  ```bash
  launchctl unload ~/Library/LaunchAgents/com.openpanda.node.plist   # disable
  launchctl load   ~/Library/LaunchAgents/com.openpanda.node.plist   # enable
  ```

- **Linux** (systemd user unit):

  ```bash
  systemctl --user disable --now openpanda.service   # disable
  systemctl --user enable  --now openpanda.service   # enable
  ```

- **Windows** (logon scheduled task):

  ```powershell
  schtasks /Delete /TN OpenPandaNode /F        # disable and delete
  ```

## Uninstall

The single entry point is `panda uninstall` (identical on all three
platforms) — no more manual directory deletion:

```bash
panda uninstall             # scan → list delete/keep plan → type `confirm` → auto-backup → allowlist delete
```

- **Allowlist deletion**: removes only OpenPanda's own products (the
  binary, the PATH marker block, config.yaml, the database and runtime
  data); `memory/`, `projects/`, `skills/` and other user assets are
  **kept** by default and marked in the listing. Distribution
  directories installed by the one-line script / self-update (`bin/`,
  `adapters/`, `drivers/`, example configs) are also swept — on Linux,
  when they share a root with storage, only distribution files are
  touched and data is kept; a Homebrew install prompts you to run
  `brew uninstall openpanda`, and a source checkout (with
  `go.mod`/`.git`) is never mistaken for an install.

- **Automatic backup**: before deleting, config and data are packed into
  `~/openpanda-backup-<timestamp>.zip` for rollback (`--no-backup`
  skips it).

- **`--dry-run`**: prints the plan and deletes nothing; **`--yes`**:
  skips the confirmation for scripted runs.

### Delete user data too: `--purge`

```bash
panda uninstall --purge
```

`--purge` requires a **second confirmation** beyond the first (type
`purge`): on confirmation, `memory/`, `projects/`, `skills/`, work
directories and other user-level assets are deleted along with the
backup (they are inside the backup zip, so they can still be restored);
declining deletes **nothing**. Combined with `--yes` it skips both
confirmation layers — use with care.

### Backup only, delete nothing: `--backup-only`

```bash
panda uninstall --backup-only
```

Performs just the backup (writes `~/openpanda-backup-<timestamp>.zip`)
and deletes nothing — handy for archiving before an upgrade.

After uninstalling, `panda doctor` re-checks the environment (it should
report `panda` is no longer available).

`panda uninstall` **also disables auto-start** along the way: on macOS
it boots out the LaunchAgent (`launchctl bootout`), on Linux it disables
the user systemd unit (`systemctl --user disable --now`), and on Windows
it deletes the `OpenPandaNode` logon scheduled task (`schtasks
/Delete`). If you registered auto-start manually (e.g. under a different
service name), it is outside the cleanup scope — run the disable command
from "manual control" once more.

## Deployment on a cloud host / public IP

`network.exposure_mode` decides what faces outward: a fresh install defaults to
`lan`, where the bus binds `0.0.0.0:7836` (every interface), the UDP plane
follows on the bus port (unless `udp_listen: "off"`) and LAN discovery binds
`:7837` — devices on the same network can discover and pair with the node out
of the box — while the console stays on `127.0.0.1:7840`. `loopback` pulls the
bus, console and UDP plane back to `127.0.0.1` and turns discovery off, leaving
a node only this machine can use; `public` additionally requires a stable
`shared_secret` and `panel_token`, disables discovery and refuses cleartext
dials. Existing configs are left alone: one that states an `exposure_mode` —
including the `loopback` `panda init` wrote for 0.1.5–0.1.7 — keeps it, and one
that only declares `listen_addr` / `panel_addr` / `udp_listen` is treated as
`legacy` and keeps its pre-0.1.5 binds, so upgrading never moves a port.
**On a host with a public IP `0.0.0.0` is a public bind**: there, follow the
order below and switch to `public`, or bind `listen_addr` to the overlay or to
loopback.

A daemon generates and persists a `shared_secret` at boot and listens on the configured bus address. Whether an unknown device can connect depends on the bind and network policy; even if it connects, it cannot pass the HMAC membership check or submit a task. Holding
the shared secret is `mesh` membership, which accepts delegated tasks
automatically (remote execution). There is no per-device or
per-authorized-user admission list in this release.

`--lan` and `panda service install --lan` bind the console to `0.0.0.0` too,
where cleartext HTTP is guarded only by a Bearer token and both the token and
task contents are sniffable on the path — do not use it directly on the public
internet.

Configuration order:

1. Set `network.exposure_mode: public` on a cloud host (or `lan` for a private
   network only), then bind `network.listen_addr` to the Tailscale / WireGuard
   overlay interface; set `udp_listen: "off"`, `discovery_addr: "off"` and
   `discovery_auto_dial: false`.
2. Allow only the overlay subnet and port inbound in the security group. A
   fresh install listens on every interface, so until the mode is changed do
   not open port 7836 to `0.0.0.0/0`. The table distinguishes fresh installs
   from explicit networking.

   | Port | Purpose | Fresh install (lan) | Explicit networking |
   | --- | --- | --- | --- |
   | 7836/TCP | inter-node WebSocket bus | `0.0.0.0` | loopback pulls it back to `127.0.0.1`; public / overlay use `listen_addr` |
   | 7836/UDP | datagram plane (same port as bus by default) | follows the bus, every interface | `udp_listen`; empty follows the bus, or off |
   | 7837/UDP | LAN discovery | `:7837` | same for lan; off for loopback and public |
   | 7840/TCP | web console | `127.0.0.1` | `0.0.0.0` with `--lan` |
   | dynamic | artifact preview and project devservers | loopback | `0.0.0.0` with `--lan` |

3. Keep the console on `127.0.0.1` behind an nginx / Caddy TLS reverse proxy;
   write peers that cross a public link as `wss://host:port`, not `ws://`.
4. Inject `OPENPANDA_SHARED_SECRET` and `OPENPANDA_PANEL_TOKEN` via the
   environment with a stable `panel_token`; confirm the short authentication
   string by hand in `panda pair` instead of using `--yes`. On a non-loopback
   bind, keep auto-login URLs containing the token out of logs, chat and
   tickets.
5. Configure `guarded` / `open` trust tiers explicitly for public-link peers;
   do not let the default `mesh` auto-delegation cover that link.

Verify the listening surface with `ss -lntup | grep panda` (Linux) or
`lsof -nP -iTCP -sTCP:LISTEN | grep panda` (macOS). The deployment red lines
and leak handling are in `SECURITY.en.md`. Rotating the secret exiles every
existing node; per-node authorization and verifiable admission are outside
0.1.x.

## Publishing a new release

1. Merge the change into `main`, confirm that commit's **Gate is green**,
   then tag: `git tag v0.2.1 && git push origin v0.2.1` (two caveats:
   the CHANGELOG must already contain a section for that version or the
   release pipeline refuses to publish; the release pipeline checks the
   Gate conclusion for **the same commit** — if there is no push-triggered
   Gate run, or the conclusion is not success, it refuses to publish and
   reports an error).
2. `.github/workflows/release.yml` builds cross-platform → packages
   `.tar.gz`/`.zip` → generates `checksums.txt` → publishes the GitHub
   Release.
3. Pre-releases (tags with a hyphen, e.g. `v0.0.9-beta`, `v0.0.8-alpha`,
   `v1.0.0-rc1`) are automatically marked **pre-release**: they never
   become the repository's Latest, `releases/latest` still points at the
   last stable release, and the one-line installer only installs stable
   releases; they also do **not** sync the Homebrew tap.
4. Once live:

   - The one-line scripts in the project README / `docs/install.md`
     install the latest **stable** release (to install a pre-release,
     specify it explicitly, e.g. `--version 1.0.0-rc1`);

   - Homebrew users run `brew upgrade openpanda`; only **stable**
     releases produce a formula with a pinned SHA-256 synced to the tap.

## Troubleshooting

- **`panda not found`**: open a new terminal so PATH takes effect, or
  `export PATH="$HOME/.local/bin:$PATH"` manually.

- **Checksum failure**: the download may have been corrupted by a
  proxy/resume — just re-run (the script uses a fresh temporary
  directory).

- **Unsupported system/architecture**: the script reports a clear error;
  releases currently ship `darwin/linux/windows` on `amd64` and `arm64`,
  plus lite builds for `linux-amd64/arm64/armv7` (32-bit ARM is
  lite-only).

- **Daemon won't start**: run `panda doctor` and `panda init` first;
  when `network.shared_secret` is empty the daemon mints one and writes
  it back to the config (`panda init` also pre-generates one) — only if
  minting itself fails does it skip the WS listener and the node falls
  back to standalone (fail-closed, rejecting unauthenticated peers). If
  the node was previously in a mesh and the secret was lost, the daemon
  warns loudly rather than silently rotating the key.

- **A peer across the public internet/NAT can't connect**: when neither
  side can dial the other, configure `punch:<node-id>` (the peer's node
  name) in `network.peers` — hole-punch coordination is relayed through
  already-connected nodes inside the mesh, and both sides' UDP ports
  only need outbound (no inbound mapping). In extreme cases such as
  symmetric NAT where punching fails, retries continue; logs carry the
  `punch offer failed`/`udp:` prefixes for inspection.
  `network.udp_listen: "off"` disables the datagram plane entirely.
