#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Shared adapter runtime for PANDA Commander (pi-style harness layering).

Every adapter under adapters/ is a thin "how do I call this CLI" layer on top
of this module; the shared runtime lives here, once:

  * wire contract  — stdin JSON request {prompt, timeout_s, cwd} and stdout
    JSON result {ok, result, exit_code, tokens, cost} (read_request / emit).
    The request may additionally carry {resume, tools_policy} and the result
    {usage, session_id} — all optional, older sides ignore unknown keys.
    "resume" carries the agent session id a previous run returned so a
    follow-up round continues the agent's own conversation instead of
    cold-starting; "tools_policy" is minimal (adapter's safe tool whitelist)
    or extended (no whitelist restriction); "authorized" carries the
    operator's tier-2 consent, and an adapter whose CLI gates its own tool
    calls lifts that gate for the run instead of re-parking the task.
    "usage" is the structured token breakdown; "session_id" is what a later
    run can resume with.
  * watchdog       — the timeout covers the WHOLE run, not just the tail
    after stdout EOF: the stream loop blocks on the CLI's pipe, so a timer
    thread kills the process tree at the deadline and the closed pipes
    unblock the readers
  * tree cleanup   — the CLI runs in its own process group; kill_tree
    SIGKILLs the whole group so children cannot hold the pipes open
  * diagnostics    — stderr drains on a background thread (a chatty CLI can
    never fill the pipe buffer and deadlock the loop) and is returned for
    failure diagnosis
  * progress       — NDJSON {"type":"progress","note":…} on stderr, parsed
    by the Go harness (internal/commander/adapter.go progressWriter)
  * events         — NDJSON {"type":"event","ev":…,…} on the same channel,
    carrying the agent's structured activity (assistant text, thinking,
    tool_use/tool_result pairs, sub-agent blocks keyed by parent id).
    The Go harness records them as typed task events; the display layer
    renders them as a nested transcript — every agent activity is a node.

The request may additionally carry {system_prompt, result_schema,
mcp_config, max_budget_usd, effort, session} (see Request). "session"
asks the adapter to keep the agent CLI alive across turns: the adapter
then reads {"type":"user","text":…} lines from stdin and emits one result
envelope per turn on stdout instead of exiting after the first.

This module never prints secrets.
"""
import atexit
from collections import deque
import errno
import hashlib
import json
import os
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time

DEFAULT_TIMEOUT = 600

# Upper bound on captured stderr, in bytes. The Go side caps its own capture
# (internal/executil/capture.go); a session adapter can stay alive for many
# turns and a chatty CLI can otherwise emit gigabytes inside one 600 s
# timeout window.
STDERR_CAPTURE_LIMIT = 256 * 1024
_STDERR_TRUNCATED = "[stderr truncated: %d bytes dropped]\n"


class BoundedChunks:
    """Captured stderr chunks with a fixed byte budget.

    Oldest chunks are dropped first: a CLI's actual failure reason lives at
    the tail. A marker is kept so the diagnostic never pretends to be complete.
    Callers can join it like any iterable. Iteration returns a locked snapshot
    so a join cannot race an append. The small truncation marker sits outside
    the payload budget; empty chunks consume no space.
    """

    def __init__(self, limit=STDERR_CAPTURE_LIMIT):
        if limit < 0:
            raise ValueError("stderr capture limit must not be negative")
        self.limit = limit
        self._chunks = deque()
        self._bytes = 0
        self._dropped = 0
        self._lock = threading.Lock()
        self._eof = threading.Event()

    def clear(self):
        with self._lock:
            self._chunks.clear()
            self._bytes = 0
            self._dropped = 0

    def mark_eof(self):
        self._eof.set()

    def wait_eof(self, timeout=1.0):
        return self._eof.wait(timeout)

    def append(self, chunk):
        text = chunk if isinstance(chunk, str) else str(chunk)
        if not text:
            return
        encoded = text.encode("utf-8", "replace")
        n = len(encoded)
        dropped = 0
        if n > self.limit:
            # Slice bytes, then discard a partial leading code point. A
            # character-count slice can exceed the UTF-8 budget fourfold.
            tail = encoded[-self.limit:] if self.limit else b""
            text = tail.decode("utf-8", "ignore")
            kept = len(text.encode("utf-8"))
            dropped, n = n - kept, kept
        with self._lock:
            self._dropped += dropped
            while self._bytes + n > self.limit and self._chunks:
                old = self._chunks.popleft()
                old_n = len(old.encode("utf-8", "replace"))
                self._bytes -= old_n
                self._dropped += old_n
            if text:
                self._chunks.append(text)
                self._bytes += n

    def __len__(self):
        with self._lock:
            return len(self._chunks) + bool(self._dropped)

    def __iter__(self):
        with self._lock:
            snapshot = list(self._chunks)
            if self._dropped:
                snapshot.insert(0, _STDERR_TRUNCATED % self._dropped)
            return iter(snapshot)


# ---- cross-process probe cache -------------------------------------------
#
# Adapters are one process per task, so a roster/flags probe memoized in a
# module global still pays its subprocess on every dispatch. This cache lets a
# probe's *successful* answer survive between tasks (keyed by the CLI's own
# fingerprint, so an upgrade invalidates it) without ever being required for
# correctness: every read and write failure is a miss. Secrets are never
# stored — callers cache public catalogue/flag data only.

_CACHE_OFF_VALUES = ("0", "false", "no", "off")


def cache_enabled():
    """Whether cross-process caching is on (OPENPANDA_ADAPTER_CACHE=0 disables)."""
    value = os.environ.get("OPENPANDA_ADAPTER_CACHE", "").strip().lower()
    return value not in _CACHE_OFF_VALUES


def cache_dir():
    """The adapter cache directory, created lazily by cache_put."""
    explicit = os.environ.get("OPENPANDA_CACHE_DIR", "").strip()
    if explicit:
        return explicit
    if sys.platform == "win32":
        base = os.environ.get("LOCALAPPDATA", "").strip()
        if base:
            return os.path.join(base, "openpanda", "cache")
    else:
        base = os.environ.get("XDG_CACHE_HOME", "").strip()
        if not base:
            home = os.path.expanduser("~")
            if home and home != "~":
                base = os.path.join(home, ".cache")
        if base:
            return os.path.join(base, "openpanda")
    # No home to write to (service accounts, containers): a per-user temp dir
    # still shares across the tasks of one session.
    if hasattr(os, "getuid"):
        suffix = str(os.getuid())
    else:
        suffix = re.sub(r"[^A-Za-z0-9_.-]", "_", os.environ.get("USERNAME") or "user")
    return os.path.join(tempfile.gettempdir(), "openpanda-cache-" + suffix)


def _cache_file(name, key):
    digest = hashlib.sha256(key.encode("utf-8")).hexdigest()[:40]
    safe = re.sub(r"[^A-Za-z0-9_.-]", "_", name) or "cache"
    return os.path.join(cache_dir(), "adapter-%s-%s.json" % (safe, digest))


def _private_dir(directory):
    """Create the cache directory 0700, and distrust one already there that is
    not ours. The cache holds model rosters and priced catalogues; the temp-dir
    fallback lives in a world-writable tree, where a directory another user
    created first is theirs to swap files in. Returns False when the directory
    cannot be trusted."""
    try:
        os.makedirs(directory, mode=0o700, exist_ok=True)
        st = os.stat(directory)
        if hasattr(os, "getuid") and st.st_uid != os.getuid():
            return False
        if hasattr(os, "getuid") and st.st_mode & 0o077:
            os.chmod(directory, 0o700)
        return True
    except Exception:
        return False


def _trusted_dir(directory):
    """Whether a cache directory may be read from. Unlike _private_dir this
    never creates or repairs anything: a reader only decides. The temp-dir
    fallback sits in a world-writable tree, so a directory another account
    created first would let it plant the roster a probe reads."""
    try:
        if not os.path.isdir(directory):
            return False
        st = os.stat(directory)
        if hasattr(os, "getuid") and st.st_uid != os.getuid():
            return False
        if hasattr(os, "getuid") and st.st_mode & 0o077:
            return False
        return True
    except Exception:
        return False


def cache_get(name, key, ttl_s):
    """Return a cached value for (name, key), or None on miss/expiry/failure."""
    if not cache_enabled() or not key:
        return None
    if not _trusted_dir(cache_dir()):
        return None
    try:
        with open(_cache_file(name, key), "r", encoding="utf-8") as fh:
            doc = json.load(fh)
        if not isinstance(doc, dict):
            return None
        age = time.time() - float(doc.get("ts", 0))
        # A timestamp in the future means the wall clock moved backwards (an NTP
        # correction, a dual-boot reboot into the older system). Treat it as
        # expired: the alternative is an entry that stays "fresh" until the
        # clock catches up, which can be hours.
        if age < 0 or age > ttl_s:
            return None
        return doc.get("value")
    except Exception:
        return None


def cache_put(name, key, value):
    """Best-effort write of one cached value; failures only cost a future miss."""
    if not cache_enabled() or not key:
        return
    try:
        directory = cache_dir()
        if not _private_dir(directory):
            return
        path = _cache_file(name, key)
        tmp = "%s.%d.tmp" % (path, os.getpid())
        # 0600 through os.open: the default umask would leave the catalogue
        # readable by every account on the machine. fsync before the rename so a
        # power loss cannot publish a truncated file.
        fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump({"ts": time.time(), "value": value}, fh)
            fh.flush()
            os.fsync(fh.fileno())
        os.replace(tmp, path)
    except Exception:
        pass


def file_fingerprint(path):
    """Identity of one file: absolute path, size and nanosecond mtime.

    An upgrade rewrites the binary, so the fingerprint changes and every
    cached probe keyed by it misses — no TTL guesswork about releases.
    Unreadable paths fingerprint as "" (callers then skip the cache).
    """
    if not path:
        return ""
    try:
        st = os.stat(path)
        return "%s|%d|%d" % (os.path.abspath(path), st.st_size, st.st_mtime_ns)
    except Exception:
        return ""


def which_fingerprint(name):
    """Fingerprint the CLI that name resolves to on PATH ("" when absent)."""
    try:
        resolved = shutil.which(name) or ""
    except Exception:
        resolved = ""
    return file_fingerprint(resolved)


# Live child procs, tracked so a cancellation that reaches the adapter as
# SIGTERM can take the CLI tree down with it: the daemon kills the adapter's
# process GROUP, but GROUP_KW puts every CLI in its own session — outside
# that group's reach. Without this a cancelled task left the agent burning
# tokens as an orphan (observed live: opencode ran 50s+ past the cancel).
# Dead members stay in the set (an adapter process is one request, a handful
# of spawns at most); the sweep poll()s each so a pid reused as another
# group's leader is never signalled.
_LIVE_PROCS = set()


def _popen(*args, **kw) -> "subprocess.Popen":
    # The generic argument (bytes vs str pipes) is the caller's business: this
    # wrapper only registers the proc for the cancel sweep and forwards the
    # spawn verbatim, so it must not pin the mode. Left bare, the checker
    # resolves it to Popen[str] from the **kw it cannot read and then rejects
    # the binary call sites; the callers that know the mode annotate their own
    # local (`proc: subprocess.Popen[bytes]`).
    # Popen changes the kernel cwd but inherits the launcher's PWD. Some
    # CLIs use that variable to select the project for their file tools.
    if kw.get("cwd") and os.name == "posix":
        env = dict(kw["env"]) if kw.get("env") is not None else os.environ.copy()
        env["PWD"] = os.path.abspath(kw["cwd"])
        kw["env"] = env
    proc = subprocess.Popen(*args, **kw)
    _LIVE_PROCS.add(proc)
    return proc


def _reap_children():
    for proc in list(_LIVE_PROCS):
        try:
            if proc.poll() is None:
                kill_tree(proc)
        except Exception:
            pass


# Cleanup registered by adapters that materialise state on disk (a throwaway
# HOME, a provider config carrying the API key, a rewritten CLI settings file).
# atexit alone is not enough: _terminate_children exits with os._exit, which
# skips atexit handlers, so a cancelled run — `panda cancel`, a daemon
# shutdown, a watchdog timeout — would leave that state behind, and on Windows
# %TEMP% survives reboots. One list serves both exit paths.
_CLEANUP = []


def at_cleanup(fn, *args, **kwargs):
    """Register work that must run before the process exits, including signals."""
    _CLEANUP.append((fn, args, kwargs))


def _run_cleanup():
    # LIFO, like atexit: a restore registered after a mkdtemp must run before
    # the directory it reads from disappears.
    while _CLEANUP:
        fn, args, kwargs = _CLEANUP.pop()
        try:
            fn(*args, **kwargs)
        except Exception:
            pass


def _terminate_children(signum, _frame):
    _reap_children()
    _run_cleanup()
    os._exit(128 + (signum or 15))


atexit.register(_run_cleanup)
atexit.register(_reap_children)
if sys.platform != "win32":
    signal.signal(signal.SIGTERM, _terminate_children)
    # A stray Ctrl-C group signal reaches the whole foreground group —
    # the default KeyboardInterrupt unwind would exit leaving the CLI
    # running, the same orphan shape as an uncaught SIGTERM.
    signal.signal(signal.SIGINT, _terminate_children)


def _force_utf8_stdio():
    """Pin the adapter's own stdio to UTF-8, in both directions.

    The wire contract is UTF-8 JSON: the Go harness marshals the request as
    UTF-8 and decodes stdout/stderr the same way. Python on Windows defaults
    redirected stdio to the ANSI codepage instead (cp936 on zh-CN — UTF-8
    mode is not the default until 3.15), so without this the request prompt
    decodes as mojibake before main() ever sees it, and every result/event
    line written back is re-encoded as GBK — which the Go JSON decoder
    replaces with U+FFFD runs. errors="replace" keeps a stray undecodable
    input byte from crashing the read path instead of being reported.
    """
    for stream in (sys.stdin, sys.stdout, sys.stderr):
        # Duck-typed on purpose: only io.TextIOWrapper has reconfigure, and the
        # stream can be something else entirely (pythonw leaves it None, a test
        # harness swaps in StringIO). Probing the attribute says that in one
        # line and keeps the type checker honest about the stdio protocol.
        reconfigure = getattr(stream, "reconfigure", None)
        if reconfigure is None:
            continue
        try:
            reconfigure(encoding="utf-8", errors="replace")
        except (ValueError, OSError):
            pass


_force_utf8_stdio()


def decode_cli(raw):
    """Decode agent-CLI output bytes: UTF-8 passes through untouched, and on
    Windows anything else falls back to the system ANSI codepage — the same
    GBK-to-redirected-pipe case executil.normalizeWithCodePage covers on the
    Go side for native captures. Other platforms keep the UTF-8 contract
    with U+FFFD markers rather than guessing an encoding."""
    try:
        return raw.decode("utf-8")
    except UnicodeDecodeError:
        if sys.platform == "win32":
            return raw.decode("mbcs", errors="replace")
        return raw.decode("utf-8", errors="replace")

# An adapter's whole result travels as one JSON line on stdout, and the Go side
# retains a bounded amount of it (executil.Capture, 8 MiB): a chatty CLI that
# overruns that cap does not get a truncated result, it gets none at all,
# because the surviving bytes are no longer parseable JSON and the run reads as
# "adapter output not JSON" after the work was already done. So the result is
# bounded here, where it is still structured. 200k characters is far more than
# a human reads and far less than the cap.
MAX_RESULT_CHARS = 200_000
TRUNCATION_MARKER = "\n...[中间已截断，完整输出留在执行节点]...\n"

# POSIX: run the CLI in its own process group so a timeout kills the whole
# tree — the CLI's children inherit the stdout pipe and keep it open after
# the parent dies, which would leave the read loop blocked.
# Windows: CREATE_NEW_PROCESS_GROUP is the closest equivalent, and kill_tree
# uses taskkill /T there because there is no killpg.
if sys.platform == "win32":
    GROUP_KW = {"creationflags": getattr(subprocess, "CREATE_NEW_PROCESS_GROUP", 0)}
else:
    GROUP_KW = {"start_new_session": True}


class UnsafeShimCommand(FileNotFoundError):
    """A .cmd/.bat shim reachable only through cmd.exe, carrying arguments
    cmd would reinterpret as shell syntax. Subclasses FileNotFoundError so
    the adapters' existing spawn-failure branches handle it as "cannot run
    this binary"; the message is what the task result then shows."""


def _cmd_safe_line(args):
    """Build a cmd.exe command line that carries argv as DATA.

    Quoting each argument keeps cmd's metacharacters (& | < > ( ) ^) literal.
    Two shapes cannot be quoted away and are refused instead: % and ! perform
    variable expansion even inside quotes, and an embedded double quote ends
    the quoted region, handing what follows back to cmd's parser — an
    argument `a"&calc"` would run `calc`. Line breaks are folded for the same
    reason the old list2cmdline fallback folded them: a batch file's %* ends
    an argument at the first break.
    """
    parts = []
    for arg in args:
        arg = _flatten_newlines(str(arg))
        if "\x00" in arg:
            raise UnsafeShimCommand("adapter argument contains a NUL byte")
        if any(ch in arg for ch in '%!"'):
            raise UnsafeShimCommand(
                "cannot launch this .cmd/.bat shim: an argument contains "
                "%% ! or a double quote, which cmd.exe would reinterpret as "
                "shell syntax. Install the CLI as a native .exe or as a shim "
                "whose target can be resolved.")
        # Backslashes before the closing quote would escape it in the C
        # runtime's argv parser; doubling them keeps the argument intact.
        trailing = len(arg) - len(arg.rstrip("\\"))
        parts.append('"' + arg + "\\" * trailing + '"')
    return " ".join(parts)


def resolve_argv(cmd):
    """Resolve cmd[0] to something CreateProcess can actually run on
    Windows; POSIX returns cmd untouched.

    npm/bun-installed agent CLIs land on PATH as `name.cmd` shims. A bare
    Popen([name, ...]) then raises FileNotFoundError for a binary the
    user can plainly run (CreateProcess has no PATHEXT search), and even
    when a shim does run, its %* forwarding mangles quoted/newline
    arguments — the task prompt rides argv, so the CLI errors out with
    its usage line instead of doing work. Resolve through PATH (plus the
    global bin dirs a service-session PATH drops), prefer the real .exe
    the shim wraps, and fall back to COMSPEC invocation with
    list2cmdline quoting.
    """
    if sys.platform != "win32" or not cmd:
        return cmd
    exe = cmd[0]
    if os.path.isfile(exe):
        found = exe
    else:
        found = _win_which(exe)
    if not found:
        return cmd  # let the spawn raise FileNotFoundError honestly
    if found.lower().endswith((".cmd", ".bat")):
        prefix = _shim_exe(found)
        if prefix:
            return prefix + cmd[1:]
        # A wrapper the static unwrap cannot read — a localization launcher,
        # for instance, whose body re-execs whatever `claude` PATH resolves to
        # once its own directory is filtered out. Follow the same rule and take
        # the next candidate, because going through the shell is not survivable
        # for this adapter: a batch file's %* re-expansion mangles quoted
        # arguments, and a pretty-printed JSON Schema handed to
        # `claude --json-schema` arrives as its first character alone — the CLI
        # then fails every run with `--json-schema is not valid JSON: JSON Parse
        # error: Unterminated string`, and the task never starts.
        alt = _win_which_next(os.path.basename(exe), os.path.dirname(found))
        if alt and os.path.normcase(alt) != os.path.normcase(found):
            alt_prefix = _shim_exe(alt) if alt.lower().endswith((".cmd", ".bat")) else [alt]
            if alt_prefix:
                return alt_prefix + cmd[1:]
        comspec = os.environ.get("COMSPEC") or "cmd.exe"
        # Nothing else to try. The COMSPEC route is a shell, so the arguments
        # are quoted for cmd (list2cmdline speaks CreateProcess, not cmd.exe,
        # and leaves & | < > % alone) and arguments cmd cannot carry are
        # refused above rather than handed to its parser.
        line = _cmd_safe_line([found] + cmd[1:])
        return [comspec, "/d", "/s", "/c", '"' + line + '"']
    return [found] + cmd[1:]


def _win_which_next(exe, skip_dir):
    """The next `exe` on PATH, ignoring the directory that already answered.

    A launcher shim that cannot be statically unwrapped usually exists to
    filter itself out of PATH and re-exec the CLI it shadows (the zh-CN
    wrapper for `claude` does exactly this). Resolving the same way here keeps
    the spawn off the shell entirely: the alternative on PATH is either a real
    `.exe` or an npm shim, and both hand their arguments through untouched.
    """
    if not exe:
        return None
    try:
        skip = os.path.normcase(os.path.abspath(skip_dir))
    except OSError:
        skip = ""
    for d in (os.environ.get("PATH") or "").split(os.pathsep):
        if not d:
            continue
        try:
            if skip and os.path.normcase(os.path.abspath(d)) == skip:
                continue
        except OSError:
            pass
        for ext in (".exe", ".cmd", ".bat"):
            cand = os.path.join(d, exe + ext)
            if os.path.isfile(cand):
                return cand
    return None


def _flatten_newlines(arg):
    """Fold line breaks out of one argument on its way to a .cmd shim.

    A batch file re-expands its arguments through %*, and that expansion ends
    an argument at the first line break: a pretty-printed JSON Schema arrived
    as the single character "{" (→ `--json-schema is not valid JSON`), and a
    multi-line `--append-system-prompt` lost every line after the first.
    A break becomes a space; what is lost is whitespace between JSON tokens or
    between the lines of a prose rider, which neither receiver reads as
    content.
    """
    if "\n" not in arg and "\r" not in arg:
        return arg
    return arg.replace("\r\n", " ").replace("\r", " ").replace("\n", " ")


def _win_which(exe):
    """shutil.which plus the npm/bun/scoop global-bin dirs a headless
    session's PATH often drops (Task Scheduler does not inherit the
    interactive user's environment)."""
    try:
        found = shutil.which(exe)
    except Exception:
        found = None
    if found:
        return found
    dirs = []
    appdata = os.environ.get("APPDATA")
    profile = os.environ.get("USERPROFILE")
    programfiles = os.environ.get("ProgramFiles")
    if appdata:
        dirs.append(os.path.join(appdata, "npm"))
    if profile:
        dirs += [os.path.join(profile, "AppData", "Roaming", "npm"),
                 os.path.join(profile, ".bun", "bin"),
                 os.path.join(profile, "scoop", "shims")]
    if programfiles:
        dirs.append(os.path.join(programfiles, "nodejs"))
    for d in dirs:
        for ext in (".exe", ".cmd", ".bat"):
            cand = os.path.join(d, exe + ext)
            if os.path.isfile(cand):
                return cand
    return None


def _shim_exe(shim_path):
    """Resolve what a .cmd/.bat shim launches, as an argv prefix, or None.

    Three shapes, in order: a sibling `name.exe` (bun and some npm
    packages); a quoted .exe path inside the shim body (%~dp0 resolved);
    or the npm cmd-shim form — `"%_prog%" "%dp0%\\node_modules\\..."`
    — which becomes [node, script]. That last case matters most: it
    bypasses cmd.exe and the shim's %* forwarding entirely, so the task
    prompt rides argv with full fidelity instead of being requoted (and
    silently dropped) by cmd."""
    sibling = os.path.splitext(shim_path)[0] + ".exe"
    if os.path.isfile(sibling):
        return [sibling]
    try:
        with open(shim_path, "r", errors="replace") as fh:
            body = fh.read()
    except OSError:
        return None
    shim_dir = os.path.dirname(shim_path) + os.sep

    def resolve(p):
        p = p.replace("%~dp0", shim_dir).replace("%dp0%", shim_dir)
        p = p.replace("\\", os.sep).replace("/", os.sep)
        return os.path.normpath(p)

    # The npm cmd-shim pattern first: its body also names node.exe, and the
    # generic .exe scan below would mistake the interpreter for the target.
    script = None
    for match in re.finditer(r'"([^"]*%dp0%[^"]*)"', body):
        cand = resolve(match.group(1))
        if os.path.isfile(cand) and not cand.lower().endswith(".exe"):
            script = cand
            break
    if script:
        node = None
        prog = re.search(r'SET\s+"?_prog=(%dp0%\\[^"\r\n]*?\.exe)"?', body, re.I)
        if prog:
            cand = resolve(prog.group(1))
            if os.path.isfile(cand):
                node = cand
        if not node:
            node = _win_which("node") or "node"
        return [node, script]
    # A launcher shim — "<interpreter.exe>" "<script>" %* — the shape a
    # hand-written wrapper or a venv's console script uses (and the shape the
    # adapter contract tests generate on Windows). Both halves are quoted
    # paths, so the pair resolves to [interpreter, script] and the spawn skips
    # cmd.exe and its %* requoting. Without this branch the single-.exe scan
    # below would return the interpreter alone and drop the script, so the
    # resolved command line starts `node --prompt …` and dies in node's own
    # option parser ("bad option: --prompt") — which reads like an adapter
    # bug rather than a shim the harness failed to unwrap. Pairing is by kind
    # rather than by adjacency, so a flag between the two still resolves.
    quoted = [resolve(m.group(1)) for m in re.finditer(r'"([^"]+)"', body)]
    exes = [p for p in quoted
            if p.lower().endswith(".exe") and os.path.isfile(p)]
    scripts = [p for p in quoted
               if not p.lower().endswith((".exe", ".cmd", ".bat"))
               and os.path.isfile(p)]
    if exes and scripts:
        return [exes[0], scripts[0]]
    for match in re.finditer(r'"([^"]+\.exe)"', body):
        cand = resolve(match.group(1))
        if os.path.isfile(cand):
            return [cand]
    return None


def _parse_request(raw, default_timeout):
    try:
        req = json.loads(raw) if raw.strip() else {}
    except json.JSONDecodeError:
        emit(False, "invalid request JSON", 2)
        sys.exit(0)
    if not isinstance(req, dict):
        req = {}
    return req


def read_request(default_timeout=DEFAULT_TIMEOUT):
    """Read and validate the stdin JSON contract.

    On invalid JSON the unified error result (exit_code 2) is emitted and the
    process exits. Returns a Request namespace: prompt, timeout_s, cwd (None
    when unset), resume ("" when unset) and tools_policy ("" when unset).
    """
    return _read_prompt_request(sys.stdin.read(), default_timeout)


def read_request_lined(default_timeout=DEFAULT_TIMEOUT):
    """Line-framed variant of read_request for session-capable adapters.

    The wire request is one JSON object marshalled without embedded newlines,
    so the first stdin line IS the whole request — and in session mode the
    pipe stays open for the turn lines that follow. A whole-stdin read() here
    would deadlock, so session-aware adapters must use this entry point.
    Blank lines are skipped; on EOF or invalid JSON the unified error result
    is emitted and the process exits.
    """
    while True:
        line = sys.stdin.readline()
        if line == "":
            emit(False, "empty adapter request", 2)
            sys.exit(0)
        if line.strip():
            return _read_prompt_request(line, default_timeout)


_one_shot_receipt = False


def _read_prompt_request(raw, default_timeout):
    global _one_shot_receipt
    req = _build_request(_parse_request(raw, default_timeout), default_timeout)
    _one_shot_receipt = req.prompt_receipt and not req.session
    return req


def session_prompt_delivered(requested):
    if requested is True:
        _prompt_delivered(sys.stdout)


def _one_shot_prompt_delivered():
    global _one_shot_receipt
    if _one_shot_receipt:
        _one_shot_receipt = False
        _prompt_delivered(sys.stderr)


def _prompt_delivered(stream):
    # One-shot stdout is reserved for the result object. In a session the
    # receipt travels ahead of its result on the same ordered stream.
    stream.write('{"type":"prompt_delivered","stage":"agent"}\n')
    stream.flush()


def _strip_nul(value):
    """Drop NUL bytes from a string request field.

    argv cannot carry a NUL on any platform — Popen raises ValueError for the
    whole call — and JSON decodes `\\u0000` verbatim, so a prompt pasted from
    binary data used to kill every argv-based adapter with a traceback
    instead of a task failure. The character itself carries no meaning in a
    text prompt; dropping it is lossless in practice.
    """
    return value.replace("\x00", "") if isinstance(value, str) else value


def _build_request(req, default_timeout):
    prompt = _strip_nul(req.get("prompt", ""))
    if not isinstance(prompt, str):
        prompt = ""
    try:
        timeout = int(req.get("timeout_s", default_timeout))
    except (TypeError, ValueError):
        timeout = default_timeout
    if timeout <= 0:
        timeout = default_timeout if default_timeout > 0 else DEFAULT_TIMEOUT
    cwd = _strip_nul(req.get("cwd") or None)
    resume = _strip_nul(req.get("resume") or "")
    tools_policy = _strip_nul(req.get("tools_policy") or "")
    restricted = bool(req.get("restricted"))
    authorized = bool(req.get("authorized"))
    cmd = _strip_nul(req.get("cmd") or "")
    try:
        max_turns = max(0, int(req.get("max_turns", 0) or 0))
    except (TypeError, ValueError):
        max_turns = 0
    try:
        max_budget = float(req.get("max_budget_usd", 0) or 0)
    except (TypeError, ValueError):
        max_budget = 0.0
    try:
        complexity = float(req.get("complexity", 0) or 0)
    except (TypeError, ValueError):
        complexity = 0.0
    return Request(
        prompt, timeout, cwd, resume, tools_policy, cmd, max_turns, restricted,
        system_prompt=_strip_nul(req.get("system_prompt") or ""),
        result_schema=_strip_nul(req.get("result_schema") or ""),
        mcp_config=_strip_nul(req.get("mcp_config") or ""),
        max_budget_usd=max_budget,
        effort=_strip_nul(req.get("effort") or ""),
        session=bool(req.get("session")),
        task_id=_strip_nul(req.get("task_id") or ""),
        complexity=complexity,
        authorized=authorized,
        prompt_receipt=req.get("prompt_receipt") is True and isinstance(req.get("prompt"), str),
    )


class Request:
    """The parsed adapter request; iterates as (prompt, timeout, cwd) so
    prompt, timeout, cwd = read_request() keeps working, with
    resume/tools_policy/cmd/max_turns/restricted as extra attributes."""

    def __init__(self, prompt, timeout, cwd, resume, tools_policy, cmd="",
                 max_turns=0, restricted=False, system_prompt="",
                 result_schema="", mcp_config="", max_budget_usd=0.0,
                 effort="", session=False, task_id="", complexity=0.0,
                 authorized=False, prompt_receipt=False):
        self.prompt = prompt
        self.timeout = timeout
        self.cwd = cwd
        self.resume = resume
        self.tools_policy = tools_policy
        # cmd is the argv template a generic adapter (generic.py) expands —
        # the card's agents.<name>.command field, verbatim.
        self.cmd = cmd
        # max_turns is a per-task turn cap from the task spec; adapters with
        # a turn-limit flag apply it, the rest ignore it.
        self.max_turns = max_turns
        # restricted marks an unconsented remote-origin run: the adapter must
        # expose a read-only tool face and it OUTRANKS tools_policy. The Go
        # scheduler only sends it to adapters that declare the mode, so a
        # request carrying restricted=true at an adapter that ignores it is
        # already a bug — never widen flags to work around it here.
        self.restricted = restricted
        # authorized carries the operator's tier-2 consent. An adapter whose
        # CLI gates its own tool calls lifts that gate only when this is set;
        # otherwise an approval from OpenPanda can never reach the CLI and the
        # task parks in review again with the same question (issue #165).
        # Never true together with restricted.
        self.authorized = authorized
        # system_prompt rides --append-system-prompt on CLIs that have the
        # flag: the Go side puts the static protocol riders there so the user
        # prompt carries only the task, and the stable prefix caches better.
        self.system_prompt = system_prompt
        # result_schema is a JSON Schema string for CLIs with structured
        # output (claude --json-schema): the model's final reply validates
        # against it, so status/question/delegate_requests arrive parsed
        # instead of as text markers. Adapters without the flag ignore it.
        self.result_schema = result_schema
        # mcp_config is a ready-made {"mcpServers":{…}} JSON document for
        # CLIs that accept a config flag (claude --mcp-config) — it carries
        # the panda passthrough servers without writing .mcp.json into the
        # task's work directory.
        self.mcp_config = mcp_config
        # max_budget_usd maps to --max-budget-usd where the CLI has it: the
        # task's cost ceiling enforced inside the harness. 0 = unset.
        self.max_budget_usd = max_budget_usd
        # effort names the CLI's reasoning-effort level (claude --effort).
        self.effort = effort
        # session requests the interactive mode: the adapter keeps the CLI
        # alive and serves one turn per {"type":"user","text":…} stdin line,
        # emitting a result envelope per turn (see run_session).
        self.session = session
        self.prompt_receipt = prompt_receipt
        # task_id is the OpenPanda task this run belongs to; it is already
        # injected as PANDA_TASK_ID env by the Go side — adapters that need
        # it in-band (e.g. a flag) read it here.
        self.task_id = task_id
        # complexity is the entry classifier's 0–1 difficulty score for the
        # task; adapters that pick among several served models (opencode)
        # read it to prefer their free tier on simple tasks. 0 = unset.
        self.complexity = complexity

    def __iter__(self):
        return iter((self.prompt, self.timeout, self.cwd))

    def __getitem__(self, i):
        return (self.prompt, self.timeout, self.cwd)[i]


def clamp_result(text, limit=MAX_RESULT_CHARS):
    """Bound a result string, keeping its head and its tail.

    A long run's useful parts are its start (what it set out to do) and its end
    (how it turned out — the accuracy line, the error). Dropping the tail would
    throw away the answer, so the middle goes instead.
    """
    if not isinstance(text, str) or len(text) <= limit:
        return text
    keep = limit - len(TRUNCATION_MARKER)
    if keep < 2:
        return text[:limit]
    head = keep // 2
    return text[:head] + TRUNCATION_MARKER + text[-(keep - head):]


def emit(ok, result, exit_code, tokens=None, cost=None, usage=None,
         session_id=None, extra=None, session_dead=False):
    """Write the unified adapter result JSON to stdout (one line, flushed).

    usage is the optional structured token breakdown (input_tokens /
    output_tokens / cache_* keys); session_id is the agent session a later
    run may resume. Both ride the wire only when set, so consumers that do
    not know them see the classic envelope unchanged. extra is an optional
    dict merged verbatim into the payload — the path for adapter-specific
    fields the harness passes through untouched (structured output, the
    CLI's subagent stats). Reserved envelope keys (ok/result/exit_code/
    tokens/cost/usage/session_id) cannot be overridden through it.

    session_dead marks a session-mode result whose adapter process is gone:
    the Go side's one-shot fallback keys on the session actually being
    dead, and the async process-exit marker races this envelope when the
    adapter kills the CLI on its way out — the flag is the deterministic
    witness.
    """
    payload = {
        "ok": bool(ok),
        "result": clamp_result(result),
        "exit_code": exit_code,
    }
    if tokens is not None:
        payload["tokens"] = tokens
    if cost is not None:
        payload["cost"] = cost
    if isinstance(usage, dict) and any(usage.values()):
        payload["usage"] = usage
    if session_id:
        payload["session_id"] = session_id
    if session_dead:
        payload["session_dead"] = True
    if isinstance(extra, dict):
        for k, v in extra.items():
            if k not in payload:
                payload[k] = v
    print(json.dumps(payload, ensure_ascii=False))
    sys.stdout.flush()


# Field-level bounds for typed events, in UTF-8 BYTES. An event rides one
# stderr line, and the Go harness spills any stderr line past its byte cap
# (maxProgressLine) to diagnostics — so the budgets here must bound wire
# size, not code points: 16000 CJK characters are ~48KB on the wire, and the
# event would split mid-line and be dropped instead of clamped. The CLI's
# own transcript on the node keeps the full content — these bounds are for
# the display feed.
EVENT_FIELD_LIMITS = {
    "text": 16000,
    "thinking": 16000,
    "content": 8000,
    "input": 4000,
    "note": 300,
}
EVENT_FIELD_LIMIT_DEFAULT = 8000
EVENT_TRUNC_MARK = "…[截断]"


def _clamp_str(s, limit):
    """Cut s at limit bytes of UTF-8 without splitting a code point."""
    raw = s.encode("utf-8")
    if len(raw) <= limit:
        return s
    return raw[:limit].decode("utf-8", errors="ignore") + EVENT_TRUNC_MARK


def _clamp_field(key, value):
    limit = EVENT_FIELD_LIMITS.get(key, EVENT_FIELD_LIMIT_DEFAULT)
    if isinstance(value, str):
        return _clamp_str(value, limit)
    if isinstance(value, (dict, list)):
        blob = json.dumps(value, ensure_ascii=False)
        if len(blob.encode("utf-8")) <= limit:
            return value
        # An oversized structure degrades to its truncated JSON text — the
        # display layer renders the string verbatim instead of a tree.
        return _clamp_str(blob, limit)
    return value


MAX_EVENT_LINE_BYTES = 24 * 1024


def _fit_event_line(payload):
    """Serialize payload to a UTF-8 NDJSON line within Go's maxProgressLine cap."""
    line = json.dumps(payload, ensure_ascii=False) + "\n"
    if len(line.encode("utf-8")) <= MAX_EVENT_LINE_BYTES:
        return line
    shrink_keys = ("text", "thinking", "content", "input", "note")
    for _ in range(8):
        oversize = [k for k in shrink_keys if isinstance(payload.get(k), str) and len(payload[k]) > 64]
        if not oversize:
            oversize = [k for k, v in payload.items()
                        if k not in ("type", "ev", "phase", "id", "tool_use_id", "name", "parent", "is_error")
                        and isinstance(v, str) and len(v) > 64]
        if not oversize:
            break
        key = max(oversize, key=lambda k: len(payload[k].encode("utf-8")))
        half = max(32, len(payload[key].encode("utf-8")) // 2)
        payload[key] = _clamp_str(payload[key], half)
        line = json.dumps(payload, ensure_ascii=False) + "\n"
        if len(line.encode("utf-8")) <= MAX_EVENT_LINE_BYTES:
            return line
    minimal = {k: payload[k] for k in ("type", "ev", "phase", "id", "tool_use_id", "name", "parent", "is_error")
               if k in payload}
    minimal["truncated"] = True
    return json.dumps(minimal, ensure_ascii=False) + "\n"


def emit_event(ev, phase=None, **fields):
    """Emit one typed agent-activity event as NDJSON on stderr.

    ev names the block kind — "text", "thinking", "tool_use", "tool_result"
    (plus adapter-specific kinds). Fields pass through after per-field
    bounds; "parent" carries the tool_use id a sub-agent block belongs to,
    which is what lets the display layer nest one agent's activity under the
    Task node that spawned it — the everything-is-a-node view.

    phase (optional) tags adapter bookkeeping that is not agent output. A
    "spawn" event says the task was handed to the CLI; the Go side keeps the
    startup-grace silence window open because no model has produced anything
    yet.
    """
    if ev == "tool_use":
        tool_name = str(fields.get("name") or "")
        if tool_name.lower() in {"task", "agent", "subagent", "subagent_fork", "spawn_teammate",
                                 "spawn_agent", "spawn_subagent", "delegate_task", "mcp:codex.spawn_agent"}:
            detail = fields.get("input")
            if isinstance(detail, dict):
                detail = next((detail.get(key) for key in ("description", "task", "prompt", "name", "title") if detail.get(key)), "")
            note = tool_name + (": " + str(detail) if detail else "")
            progress_kind("subagent", note[:300])
    payload = {"type": "event", "ev": ev}
    if phase:
        payload["phase"] = phase
    for k, v in fields.items():
        payload[k] = _clamp_field(k, v)
    sys.stderr.write(_fit_event_line(payload))
    sys.stderr.flush()


def progress(note):
    """Emit one progress event as NDJSON on stderr for the Go harness."""
    sys.stderr.write(json.dumps({"type": "progress", "note": note}, ensure_ascii=False) + "\n")
    sys.stderr.flush()


def progress_kind(kind, note):
    """Emit one typed progress event with a kind tag.

    The Go harness parses the optional "kind" field and records it as a
    distinct event category (e.g. "subagent" for Claude's Task tool), so
    the orchestration layer can see WHEN the agent spawns sub-agents
    instead of treating them as ordinary tool notes.
    """
    sys.stderr.write(json.dumps(
        {"type": "progress", "kind": kind, "note": note},
        ensure_ascii=False) + "\n")
    sys.stderr.flush()


def parse_json_line(line):
    """Parse one stdout line as a JSON object, or None (blank/invalid/non-dict)."""
    line = line.strip()
    if not line:
        return None
    try:
        obj = json.loads(line)
    except json.JSONDecodeError:
        return None
    return obj if isinstance(obj, dict) else None


def kill_tree(proc):
    """Kill the CLI and everything it spawned (they hold the pipes open).

    proc.kill() alone kills one process. An agent CLI is a launcher: it spawns
    node, git, ripgrep, its own MCP servers. The survivors inherit the stdout
    pipe, so the read loop never sees EOF and a timed-out task hangs forever
    instead of being reported as a timeout — which is worse than the timeout,
    because the scheduler is still holding a slot for it.
    """
    if sys.platform == "win32":
        # No killpg on Windows; taskkill /T walks the child tree. Its console
        # window is suppressed so a headless node stays headless.
        try:
            res = subprocess.run(
                ["taskkill", "/T", "/F", "/PID", str(proc.pid)],
                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                creationflags=getattr(subprocess, "CREATE_NO_WINDOW", 0),
                timeout=10,
            )
            if res.returncode == 0 or proc.poll() is not None:
                return
        except (OSError, subprocess.SubprocessError):
            pass  # taskkill missing or the process already gone
    else:
        try:
            os.killpg(proc.pid, signal.SIGKILL)
            return
        except OSError:
            pass  # group already gone — fall through to the direct kill
    proc.kill()


def run_stream(cmd, cwd=None, timeout=DEFAULT_TIMEOUT, on_line=None, on_stderr=None,
               stop_when=None, idle_after=None, idle_timeout=6.0, input=None):
    """Stream-mode runtime shared by the JSONL / stream-json adapters.

    Spawns cmd with pipes, forwards every stdout line to on_line(line), drains
    stderr on a background thread (forwarding to on_stderr if provided), and enforces
    the timeout over the WHOLE run with a watchdog that kills the process tree.

    input (optional) is written to the child's stdin, which is then closed — the
    streaming twin of run_plain's input. A prompt that does not fit an argv
    element travels this way (see claude_code's WIN_CMDLINE_SAFE): the write
    happens on its own thread because the payload can exceed the pipe buffer
    while the child is still starting up, and a synchronous write would hold
    the stdout reader this function is here to run.

    stop_when is the escape hatch for a CLI that prints its answer and then
    never exits: the line it returns True for ends the run, and the tree is
    killed there instead of waiting out the deadline. grok 1.0.67 does exactly
    that under `-p` — the turn's `end` event is the last thing it writes, and
    the process stays alive afterwards — so without this every grok task sat
    until the 600s watchdog and was then reported as a timeout even though it
    had answered. A stopped run is a completed run: it returns normally, not
    as timed_out. Pick the CLI's true terminator: grok also emits a `usage`
    event per assistant message, and that one arrives before the message's
    tool calls, so stopping there cuts a tool-using turn at its first
    sentence.

    idle_after / idle_timeout cover the CLIs whose terminator is not
    guaranteed. grok writes `end` on most turns and then sometimes just
    doesn't: the answer, its `usage` line and the text are all out, the
    process sits at 0% CPU, and `end` never comes — measured repeatedly at
    00:00 on a text-only prompt that the same command finished in four
    seconds a few minutes earlier. Waiting for `end` there is a hang. So a
    line matching idle_after arms a silence timer: any further line disarms
    it (and re-arms if it matches too), and idle_timeout seconds of quiet end
    the run the same way stop_when does — killed tree, normal return. `usage`
    is the right arm: it is written after every assistant message, so a
    tool-using turn re-arms only after its tool calls have been read.

    Returns (returncode, stderr_text, timed_out). Raises FileNotFoundError
    when the CLI binary is missing; a timeout is reported via timed_out=True
    (the tree is already dead), not via an exception.
    """
    proc = _popen(
        resolve_argv(cmd),
        stdin=subprocess.PIPE if input is not None else subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE, env=os.environ.copy(), cwd=cwd,
        **GROUP_KW,
    )
    if input is None:
        _one_shot_prompt_delivered()
    # _popen takes the pipe set as **kw, so the checker cannot see that these
    # were PIPE. Bind them once here, where the spawn is still in view, instead
    # of touching the Optional attributes at every use — and raise here rather
    # than as an AttributeError inside the drain thread, whose traceback would
    # name the thread and not the spawn.
    stdin, stdout, stderr = proc.stdin, proc.stdout, proc.stderr
    if stdout is None or stderr is None:
        raise RuntimeError("run_stream: stdout/stderr were not piped")
    err_chunks = BoundedChunks()
    drain_exc = []

    if input is not None:
        if stdin is None:
            raise RuntimeError("run_stream: stdin was requested but not piped")

        def feed():
            try:
                stdin.write(input.encode("utf-8"))
                stdin.flush()
                _one_shot_prompt_delivered()
            except (BrokenPipeError, OSError, ValueError):
                # The child exited or closed its end before reading the whole
                # payload. Its stderr already carries the real reason; a write
                # error here is a symptom, not the diagnosis.
                pass
            finally:
                try:
                    stdin.close()
                except (BrokenPipeError, OSError, ValueError):
                    pass

        threading.Thread(target=feed, daemon=True).start()

    finished = threading.Event()
    expired = threading.Event()
    proc_lock = threading.Lock()
    reaped = {"done": False}
    deadline = time.monotonic() + timeout

    def safe_kill():
        with proc_lock:
            if reaped["done"]:
                return
            kill_tree(proc)

    def safe_wait(wait_timeout=None):
        if wait_timeout is None:
            rc = proc.wait()
        else:
            rc = proc.wait(timeout=wait_timeout)
        with proc_lock:
            reaped["done"] = True
        return rc

    def drain():
        for raw in iter(stderr.readline, b""):
            chunk = decode_cli(raw)
            err_chunks.append(chunk)
            if on_stderr is not None:
                try:
                    on_stderr(chunk)
                except Exception as ex:
                    drain_exc.append(ex)
                    safe_kill()
                    break
        stderr.close()

    t = threading.Thread(target=drain, daemon=True)
    t.start()

    def watchdog():
        if finished.wait(timeout):
            return  # completed within the deadline
        expired.set()
        safe_kill()

    threading.Thread(target=watchdog, daemon=True).start()

    # Silence timer (see idle_after in the docstring). State is shared with
    # the reader loop under a lock; the watcher only ever kills the tree, so
    # the loop below finishes on stdout EOF and the run returns normally.
    idle_lock = threading.Lock()
    idle_state = {"armed": False, "last": time.monotonic(), "fired": False}

    def idle_watch():
        while not finished.is_set():
            if finished.wait(0.5):
                return
            with idle_lock:
                armed, quiet = idle_state["armed"], time.monotonic() - idle_state["last"]
            if armed and quiet >= idle_timeout:
                with idle_lock:
                    idle_state["fired"] = True
                safe_kill()
                return

    if idle_after is not None:
        threading.Thread(target=idle_watch, daemon=True).start()

    timed_out = False
    try:
        for raw_line in stdout:
            if drain_exc:
                raise drain_exc[0]
            line = decode_cli(raw_line)
            if on_line is not None:
                on_line(line)
            if stop_when is not None and stop_when(line):
                # The answer is in hand; the CLI simply does not exit (see the
                # docstring). Kill the tree and stop reading, so the caller
                # gets the run back now instead of at the watchdog.
                safe_kill()
                break
            if idle_after is not None:
                with idle_lock:
                    idle_state["armed"] = bool(idle_after(line))
                    idle_state["last"] = time.monotonic()
        if drain_exc:
            raise drain_exc[0]
        safe_wait(max(0.1, deadline - time.monotonic()))
    except subprocess.TimeoutExpired:
        safe_kill()
        safe_wait()
        timed_out = True
    except Exception:
        safe_kill()
        safe_wait()
        raise
    finally:
        finished.set()
        try:
            stdout.close()
        except Exception:
            pass
        _LIVE_PROCS.discard(proc)
        t.join(timeout=2)
    if expired.is_set():
        safe_wait()
        timed_out = True
    return proc.returncode, "".join(err_chunks), timed_out


def run_plain(cmd, cwd=None, timeout=DEFAULT_TIMEOUT,
              input: "str | bytes | None" = None, heartbeat_s=0):
    """One-shot runtime: capture stdout/stderr verbatim with a hard timeout.

    input (optional) is piped to the child's stdin — the generic adapter's
    {stdin} placeholder delivers the prompt this way, both for CLIs whose
    headless contract reads stdin and for prompts too large for an argv
    element. Unset keeps stdin at DEVNULL so a CLI that asks cannot block.

    heartbeat_s (optional) emits a progress line that often while the child
    runs. A CLI with no machine-readable stream is silent for the whole run,
    and the Go side's silence watchdog cannot tell "thinking for four minutes"
    from "hung" — a heartbeat turns that ambiguity into a visible wait.

    Returns (returncode, stdout, stderr). Raises subprocess.TimeoutExpired
    (with the whole tree already killed) when the deadline passes and
    FileNotFoundError when the binary is missing — the same contract the
    adapters had around subprocess.run, so existing except branches keep
    working.
    """
    proc: "subprocess.Popen[bytes]" = _popen(
        resolve_argv(cmd),
        stdin=subprocess.PIPE if input is not None else subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE, env=os.environ.copy(), cwd=cwd,
        **GROUP_KW,
    )
    if input is None:
        _one_shot_prompt_delivered()
    stop_beat = threading.Event()
    if heartbeat_s and heartbeat_s > 0:
        label = cmd[0] if cmd else "cli"

        def _beat():
            started = time.monotonic()
            while not stop_beat.wait(heartbeat_s):
                progress("%s still running (%ds)" % (label, int(time.monotonic() - started)))

        threading.Thread(target=_beat, daemon=True).start()
    # The child's stdin is a binary pipe (no text=True above), so keep bytes on
    # the wire: encode a str request, pass bytes through untouched.
    payload = input.encode("utf-8") if isinstance(input, str) else input
    streams = [proc.stdout, proc.stderr]
    captured = ["", ""]
    failures = []

    def drain(index):
        # Keep both ends, including the final diagnostic. Read fixed blocks
        # even when the child writes a single line without a newline.
        limit = MAX_RESULT_CHARS * 4 if index == 0 else STDERR_CAPTURE_LIMIT
        half = limit // 2
        head, tail = bytearray(), bytearray()
        size = 0
        try:
            with streams[index] as stream:
                while chunk := stream.read(65536):
                    size += len(chunk)
                    take = min(half - len(head), len(chunk))
                    head.extend(chunk[:take])
                    tail.extend(chunk[take:])
                    if len(tail) > half:
                        del tail[:-half]
            if size <= limit:
                captured[index] = decode_cli(head + tail)
            else:
                captured[index] = decode_cli(head) + TRUNCATION_MARKER + decode_cli(tail)
        except Exception as exc:
            failures.append(exc)

    readers = [threading.Thread(target=drain, args=(i,), daemon=True) for i in range(2)]
    def feed():
        try:
            with proc.stdin as stream:
                stream.write(payload)
                stream.flush()
                _one_shot_prompt_delivered()
        except (BrokenPipeError, ValueError):
            pass  # The CLI finished before consuming the whole request.
        except OSError as exc:
            if proc.poll() is None and getattr(exc, "errno", None) not in (errno.EPIPE, errno.EINVAL):
                failures.append(exc)

    if payload is not None:
        readers.append(threading.Thread(target=feed, daemon=True))
    deadline = time.monotonic() + timeout
    for reader in readers:
        reader.start()
    try:
        proc.wait(timeout=timeout)
        for reader in readers:
            reader.join(max(0, deadline - time.monotonic()))
            if reader.is_alive():
                raise subprocess.TimeoutExpired(cmd, timeout)
        if failures:
            raise failures[0]
    except BaseException:
        kill_tree(proc)
        proc.wait()
        raise
    finally:
        stop_beat.set()
        _LIVE_PROCS.discard(proc)
    return proc.returncode, captured[0], captured[1]


def resolve_binary(candidates, default=None):
    """First candidate that resolves on PATH.

    Registry and adapter used to disagree about a CLI's name: the roster probe
    accepted any of the registry's binaries while the adapter spawned one
    hardcoded name, so a `claude-code`-only install showed as installed and
    then exited 127 at dispatch. Resolving here keeps both views on the same
    answer.
    """
    for name in candidates:
        if not name:
            continue
        hit = shutil.which(name)
        if hit:
            return name
    return default or (candidates[0] if candidates else "")


def prompt_argv(prompt):
    """The prompt as a trailing argv element, guarded against leading '-'.

    A prompt that begins with a dash ("- please fix …") was parsed as a flag
    by every CLI that takes the message positionally. `--` ends option parsing;
    it is only emitted when it is needed, so the common case keeps the argv the
    contract tests pin.
    """
    if prompt.startswith("-"):
        return ["--", prompt]
    return [prompt]


def _exists_on_path(name):
    """Return True if any searchable PATH entry contains `name` (even non-executable)."""
    for directory in os.environ.get("PATH", "").split(os.pathsep):
        if not directory:
            continue
        candidate = os.path.join(directory, name)
        try:
            if os.path.exists(candidate):
                return True
        except OSError:
            continue
    return False


def run_probe(cmd, timeout=15):
    """Run a short CLI probe with process-tree cleanup on timeout.

    Unlike raw subprocess.run, this spawns in its own process group via _popen
    and tears down the entire tree via kill_tree if the launcher hangs after
    spawning helper subprocesses. Returns (returncode, stdout_bytes, stderr_bytes).
    """
    proc = _popen(
        resolve_argv(cmd),
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=os.environ.copy(),
        **GROUP_KW,
    )
    try:
        out, err = proc.communicate(timeout=timeout)
        return proc.returncode, out or b"", err or b""
    except subprocess.TimeoutExpired:
        kill_tree(proc)
        proc.communicate()
        raise


def spawn_error(ex, label, cmd=None):
    """Map a subprocess spawn/wait exception to (diagnostic, exit_code)."""
    if isinstance(ex, subprocess.TimeoutExpired):
        return label + " timed out", 124
    if isinstance(ex, UnsafeShimCommand):
        return str(ex), 126
    if isinstance(ex, FileNotFoundError):
        return label + " binary not found", 127
    if isinstance(ex, PermissionError):
        if cmd and not os.path.isabs(cmd[0]) and os.sep not in cmd[0] and not _exists_on_path(cmd[0]):
            return label + " binary not found", 127
        return label + " is not executable", 126
    if isinstance(ex, OSError) and (
            getattr(ex, "errno", None) == errno.E2BIG
            or getattr(ex, "winerror", None) == 206):
        return f"{label} argument list too large (prompt exceeded OS argv limit)", 1
    return f"{label} spawn failed: {ex}", 1


def run_simple(cmd, cwd=None, timeout=DEFAULT_TIMEOUT, label=None, input=None,
               heartbeat_s=0):
    """Full plain-adapter main loop: run cmd and emit the unified result.

    stdout is the result (verbatim); on failure the stderr diagnosis is the
    fallback text. Timeout → exit_code 124, missing binary → 127, a binary
    that is present but not executable → 126 (the shell convention), and any
    other spawn failure — an argv element past the OS limit, ENOEXEC — → 1
    with the OS error as the diagnosis: an unhandled spawn exception would
    surface upstream as "adapter output not JSON" instead of the real cause.
    input is the optional stdin payload (see run_plain).

    The whole run also lands on the transcript as one tool_use/tool_result
    pair — a CLI without a native event stream still reads as a node: the
    invocation row carries argv shape (count, not contents — the prompt is
    inside argv and must not be re-logged), the result row the bounded
    output.
    """
    label = label or (cmd[0] if cmd else "cli")
    emit_event("tool_use", id=label, name=label,
               input={"argc": max(0, len(cmd) - 1)}, phase="spawn")
    try:
        returncode, out, err = run_plain(cmd, cwd=cwd, timeout=timeout, input=input,
                                         heartbeat_s=heartbeat_s)
    except (subprocess.TimeoutExpired, FileNotFoundError, PermissionError,
            ValueError, OSError) as ex:
        diag, code = spawn_error(ex, label, cmd)
        # The invocation node never ran — pair it with an error result so
        # the transcript does not show a tool call that hangs open.
        emit_event("tool_result", tool_use_id=label, is_error=True,
                   content=diag)
        emit(False, diag, code)
        return
    emit_event("tool_result", tool_use_id=label,
               is_error=returncode != 0,
               content=out.strip() or err.strip())
    emit(returncode == 0, out.strip() or err.strip() or "(no output)", returncode)


# ---------------------------------------------------------------------------
# Session mode (stream-json input): the adapter keeps the agent CLI alive and
# serves one turn per stdin line. Used by CLIs whose print mode accepts a
# streaming input channel (claude --input-format stream-json): a supervision
# "continue" verdict then costs a message write instead of a full process
# spawn + session reload.
# ---------------------------------------------------------------------------


def spawn(cmd, cwd=None):
    """Spawn cmd with stdin/stdout pipes and a background stderr drain.

    Unlike run_stream the stdin stays open for the session's whole life.
    Returns (proc, err_chunks): err_chunks is the live, byte-bounded list the
    drain thread appends to (join it for diagnostics). Raises
    FileNotFoundError when the binary is missing.
    """
    proc: "subprocess.Popen[str]" = _popen(
        resolve_argv(cmd), stdin=subprocess.PIPE, stdout=subprocess.PIPE,
        stderr=subprocess.PIPE, text=True, encoding="utf-8", errors="replace", env=os.environ.copy(), cwd=cwd,
        **GROUP_KW,
    )
    stderr = proc.stderr
    if stderr is None:
        raise RuntimeError("spawn: stderr was not piped")
    err_chunks = BoundedChunks()

    def drain():
        try:
            for chunk in iter(stderr.readline, ""):
                err_chunks.append(chunk)
        finally:
            stderr.close()
            err_chunks.mark_eof()

    threading.Thread(target=drain, daemon=True).start()
    return proc, err_chunks


def write_line(stream, obj):
    """Write one JSON object as a line to stream and flush.

    Returns False when the pipe is already closed (the CLI died) instead of
    raising BrokenPipeError into the session loop.
    """
    try:
        stream.write(json.dumps(obj, ensure_ascii=False) + "\n")
        stream.flush()
        return True
    except (BrokenPipeError, OSError, ValueError):
        return False


class TurnDeadline:
    """Per-turn watchdog for session mode.

    start() arms a timer that kills the process tree after `seconds`; the
    caller cancels it when the turn's result event lands. A dead process
    ends the session — the loop's next read sees EOF.

    A generation stamp guards the cancel race: Timer.cancel() cannot stop a
    callback already dispatched to the timer thread, and the session reuses
    one proc across turns. Without the stamp, a result landing at the same
    instant as the deadline let the old callback kill turn N+1's process.
    """

    def __init__(self, proc):
        self._proc = proc
        self._lock = threading.Lock()
        self._timer = None
        self._gen = 0
        self.expired = False

    def start(self, seconds):
        with self._lock:
            if self._timer is not None:
                self._timer.cancel()
                self._timer = None
            self.expired = False
            self._gen += 1
            gen = self._gen
            timer = threading.Timer(seconds, self._fire, args=(gen,))
            timer.daemon = True
            self._timer = timer
        timer.start()

    def cancel(self):
        # Invalidate the outstanding callback even when it has already been
        # dispatched — the generation check in _fire is the real cancel.
        with self._lock:
            self._gen += 1
            timer = self._timer
            self._timer = None
        if timer is not None:
            timer.cancel()

    def _fire(self, gen):
        with self._lock:
            if gen != self._gen:
                return
            self.expired = True
            proc = self._proc
        if proc.poll() is None:
            kill_tree(proc)


def read_turn_lines():
    """Yield the session's turn requests: parsed {"type":"user","text":…}
    objects, skipping blank/invalid lines until stdin closes."""
    for line in sys.stdin:
        msg = parse_json_line(line)
        if msg is None or msg.get("type") != "user":
            continue
        yield msg


def selected_model(native=""):
    """Native single-model CLI choice; injection and explicit CLI env pins win.

    The preference list was validated at the configuration boundary. OpenCode
    uses its own roster-based resolver instead of this first-candidate helper.
    """
    if native or os.environ.get("OPENPANDA_INJECTED_MODEL") == "1":
        return native
    raw = os.environ.get("OPENPANDA_AGENT_MODELS", "").strip()
    if not raw:
        return ""
    try:
        models = json.loads(raw)
    except (ValueError, TypeError):
        return ""
    if not isinstance(models, list):
        return ""
    for m in models:
        if isinstance(m, str) and m.strip():
            return m.strip()
    return ""
