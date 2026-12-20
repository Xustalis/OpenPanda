#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-or-later
"""PTY integration check for TUI exit visibility and failed-turn persistence.

Two regressions this guards, both invisible to unit tests:

  1. A failed turn must persist its user+error pair. A sitting binds an
     implicit session on its first prompt, so the pair lands in the sessions
     store (tui_turn.go onDone captures pendingPrompt before resetLive wipes
     it — the order was once reversed and the pair silently vanished, leaving
     /history and the next launch with no trace of the attempt).
  2. Exiting the alternate screen must not leave the user guessing where the
     conversation went: the note names the bound session with its /resume
     hint and is printed after the screen is restored — and the terminal is
     left clean (1049l restore, kitty flags popped, 1007 off).

The model endpoint is deliberately unreachable (127.0.0.1:1, retries off), so
every submitted turn fails fast and lands in the error path — exactly the
turn whose persistence this checks. All state (db, sessions, history) goes
into a throwaway temp dir via --config and XDG_STATE_HOME; the developer's
real CLI state is never touched.

Usage: PANDA_BIN=/path/to/panda scripts/tui-exit-pty-check.py
Exit code 0 = every check holds.
"""
import atexit
import fcntl
import os
import pty
import re
import select
import shutil
import signal
import struct
import subprocess
import sys
import tempfile
import termios
import time

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
# Absolute: the child runs with cwd=tmp, so a relative PANDA_BIN would not resolve.
BIN = os.path.abspath(os.environ.get("PANDA_BIN") or os.path.join(ROOT, "bin", "panda"))
ROWS, COLS = 24, 100
ANSI_RE = re.compile(rb"\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07]*\x07|\x1b[()][A-Z0-9]")


def terms_version_current():
    """Read config.TermsVersionCurrent out of the Go source.

    The fixture has to stamp a terms_version at least as new as
    internal/config.TermsVersionCurrent, or the reconsent card opens on the
    first launch and swallows the turn this check submits. That has happened
    twice (the AGPL card, then TERMS.md bumping the revision to 3), so the
    number is parsed from the constant rather than copied: a hand-written
    literal cannot drift from the declaration it tracks.
    """
    src = os.path.join(ROOT, "internal", "config", "config.go")
    try:
        with open(src, encoding="utf-8") as fh:
            text = fh.read()
    except OSError:
        return None
    m = re.search(r"TermsVersionCurrent\s*=\s*(\d+)", text)
    return int(m.group(1)) if m else None


def make_workspace():
    """A private config + XDG state dir; everything the run writes dies here."""
    tmp = tempfile.mkdtemp(prefix="panda-tui-exit-")
    atexit.register(shutil.rmtree, tmp, True)
    version = terms_version_current()
    if version is None:
        print("tui-exit-pty-check: cannot read config.TermsVersionCurrent")
        return None, None
    cfg = os.path.join(tmp, "config.yaml")
    with open(cfg, "w", encoding="utf-8") as fh:
        fh.write(
            "node:\n"
            "  name: tui-exit-check\n"
            "model:\n"
            "  provider: openai\n"
            "  api_type: openai\n"
            "  base_url: http://127.0.0.1:1/v1\n"
            "  model: tui-exit-check\n"
            "  no_auth: true\n"
            # Negative disables retries: the unreachable endpoint fails the
            # turn immediately instead of stretching the check over backoff.
            "  max_retries: -1\n"
            "storage:\n"
            "  db_path: %s\n"
            "  artifact_path: %s\n"
            "  context_path: %s\n"
            "  memory_path: %s\n"
            "  projects_path: %s\n"
            "  skills_path: %s\n"
            "ui:\n"
            "  onboarded: true\n"
            "  terms_accepted: true\n"
            # A stale version here looks like an install that never accepted the
            # current card, so the reconsent card opens over the run.
            "  terms_version: %s\n"
            "  locale: en\n"
            % tuple([os.path.join(tmp, n) for n in
                     ("panda.db", "artifacts", "context", "memory", "projects", "skills")] + [version])
        )
    return tmp, cfg


def drain(fd, seconds, sink):
    end = time.time() + seconds
    while time.time() < end:
        r, _, _ = select.select([fd], [], [], 0.2)
        if not r:
            continue
        try:
            chunk = os.read(fd, 65536)
        except OSError:
            return
        if not chunk:
            return
        sink.append(chunk)


def send(fd, data, sink, settle):
    try:
        os.write(fd, data)
    except OSError:
        return
    drain(fd, settle, sink)


def run(cfg, tmp):
    """Drive one TUI session: splash -> submit a failing turn -> quit."""
    master, slave = pty.openpty()
    fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", ROWS, COLS, 0, 0))
    env = dict(os.environ, TERM="xterm-256color", OPENPANDA_LANG="en",
               HOME=tmp, XDG_STATE_HOME=tmp, XDG_DATA_HOME=tmp)
    env.pop("PANDA_MOUSE", None)
    proc = subprocess.Popen(
        [BIN, "--config", cfg],
        stdin=slave, stdout=slave, stderr=slave,
        env=env, cwd=tmp, close_fds=True, start_new_session=True,
    )
    os.close(slave)
    out = []
    drain(master, 2.5, out)                       # splash
    send(master, b"\r", out, 1.5)                 # enter chat
    send(master, b"ping turn\r", out, 0.3)        # submit; endpoint is dead
    # Wait for the turn to finish for real — quitting mid-turn races doneMsg
    # and would test the interrupt path, not the completed-failure path.
    deadline = time.time() + 30
    while time.time() < deadline:
        drain(master, 0.5, out)
        probe = ANSI_RE.sub(b"", b"".join(out[-3:]))
        if b"Running" not in probe and len(out) > 3:
            break
    drain(master, 2.0, out)                       # let the final frame settle
    for _ in range(2):                            # double ctrl-c quits
        send(master, b"\x03", out, 0.8)
    try:
        rc = proc.wait(timeout=8)
    except subprocess.TimeoutExpired:
        os.killpg(os.getpgid(proc.pid), signal.SIGTERM)
        rc = -1
    try:
        os.close(master)
    except OSError:
        pass
    return b"".join(out), rc


def persisted_files(tmp):
    """Every conversation record the run could have written.

    The sitting binds an implicit session on its first prompt, so turns land
    in the sessions store; the legacy bare-convo directory only holds a
    pre-session sitting or the import of one.
    """
    files = []
    for rel in (("sessions",), ("openpanda", "conversations")):
        d = os.path.join(tmp, *rel)
        if os.path.isdir(d):
            files += [os.path.join(d, n) for n in sorted(os.listdir(d))
                      if n.endswith(".json")]
    return files


def report(title, checks, failures):
    print("== %s ==" % title)
    for name, ok in checks:
        print(("  PASS  " if ok else "  FAIL  ") + name)
        if not ok:
            failures.append(name)


def main():
    if not os.access(BIN, os.X_OK):
        print("tui-exit-pty-check: %s is not executable (run `make build`)" % BIN)
        return 2
    tmp, cfg = make_workspace()
    if not cfg:
        return 2
    failures = []

    blob, rc = run(cfg, tmp)
    text = ANSI_RE.sub(b"", blob).decode("utf-8", "replace")

    persisted = ""
    for f in persisted_files(tmp):
        with open(f, encoding="utf-8") as fh:
            persisted += fh.read()

    # The note belongs to the shell that gets the terminal back: printed before
    # the last 1049l it would be erased with the alternate screen.
    restored_at = blob.rfind(b"\x1b[?1049l")
    after_exit = ""
    if restored_at >= 0:
        after_exit = ANSI_RE.sub(b"", blob[restored_at:]).decode("utf-8", "replace")

    report("exit visibility and failed-turn persistence", [
        ("TUI entered the alternate screen (1049h)", b"\x1b[?1049h" in blob),
        ("alt screen restored on exit (1049l)", restored_at >= 0),
        ("failed turn persisted the user prompt into the session store",
         "ping turn" in persisted),
        ("failed turn persisted the marked error side",
         "\\u26a0" in persisted or "⚠" in persisted),
        ("engine diagnostics stay off the terminal", "level=ERROR" not in text and "level=WARN" not in text),
        ("model error rendered in the configured locale (en)", "cannot reach the model service" in text),
        ("exit note names the saved session on the normal screen",
         " saved" in after_exit and "/resume" in after_exit),
        ("kitty keyboard flags popped on exit", b"\x1b[<u" in blob),
        ("process exited cleanly (rc=%s)" % rc, rc == 0),
    ], failures)

    if failures:
        print("\nFAILED: " + "; ".join(failures))
        return 1
    print("\nall exit-visibility checks passed")
    return 0


if __name__ == "__main__":
    sys.exit(main())
