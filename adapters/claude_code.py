#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-or-later
"""Adapter: Claude Code CLI → PANDA Commander.

Protocol (shared with codex.py / opencode.py):
  stdin:  a JSON object with keys {prompt, timeout_s, cwd} (cwd optional),
          plus optional {resume, tools_policy, restricted, max_turns,
          system_prompt, result_schema, mcp_config, max_budget_usd,
          effort, session}
  stdout: a JSON object with keys {ok, result, exit_code, tokens, cost},
          plus optional {usage, session_id, structured, subagent_stats}

Progress channel: while the agent runs, NDJSON objects are written to
stderr — {"type":"progress","note":…} for the compact status line and
{"type":"event","ev":…,…} for the structured activity stream (assistant
text, thinking, tool_use/tool_result pairs, and sub-agent blocks carrying
the parent tool_use id). The Go harness records both; the display layer
renders the event stream as a nested transcript. Anything else on stderr
is retained for failure diagnosis.

Execution mode: `claude -p --output-format stream-json --verbose` streams
one JSON event per line. With --forward-subagent-text, a Task tool's
sub-agent emits its own assistant/user events tagged with the parent's
tool_use id, so the transcript shows the delegation tree instead of a flat
log. The final `result` event carries the answer, the structured token
usage, the cost, the session id a follow-up round resumes with (--resume),
and — when the request carried result_schema — the validated
structured_output. Older CLIs without stream-json fall back to the
single-shot `--output-format json` mode; older CLIs that lack the newer
flags fall back to the v1 flag set first, so the event stream survives.

Session mode (request "session": true): the adapter reads line-framed
stdin — the request, then one {"type":"user","text":…} per turn — and runs
`claude --input-format stream-json`, forwarding each turn as a user
message and emitting one result envelope per turn. A supervision
"continue" then costs a message write instead of a process spawn and
session reload.

Tool policy: tools_policy=minimal (the default) runs under a safe file-and-
shell whitelist; tools_policy=extended drops the whitelist so the agent's
own Skills, sub-agent Task tool and any MCP servers are reachable.
restricted (unconsented remote task) narrows to a read-only face and
outranks tools_policy: on CLIs that have it this uses the native
--restricted mode (command tools removed, file tools confined to the work
dir); the flag degrade path uses the read-only --allowedTools whitelist.
The default stays minimal: unattended runs only widen their tool face
under an explicit operator choice. --permission-prompts none keeps the
run non-interactive: anything that would prompt is denied rather than
silently waited on. A consented run (request "authorized", set by a
foreground approval or --authorize) lifts the permission mode to
bypassPermissions — with nobody able to answer a prompt, acceptEdits
would auto-deny the very operations the operator just approved and park
the task in review again.

The wire contract, watchdog timeout, process-tree cleanup and stderr
diagnostics live in _harness.py; this file is only the Claude Code
difference: flags, event shapes and the plain-mode fallback.
This adapter never prints secrets.
"""
import json
import os
import shutil
import subprocess
import sys
import time

import _harness as harness

STREAM_PROGRESS_INTERVAL_S = 15.0


class _StreamActivity:
    """Throttle stream-event and thinking-token deltas into stderr progress notes."""

    def __init__(self, interval_s=STREAM_PROGRESS_INTERVAL_S):
        self.interval_s = interval_s
        self.reset()

    def reset(self):
        self.last_note_at = 0.0
        self.last_label = ""
        self.block_type = ""
        self.tool_name = ""

    def _maybe_progress(self, label):
        now = time.monotonic()
        if (self.last_note_at == 0.0
                or (now - self.last_note_at) >= self.interval_s
                or (label != self.last_label and (now - self.last_note_at) >= 3.0)):
            self.last_note_at = now
            self.last_label = label
            harness.progress(label)

    def on_stream_event(self, ev):
        inner = ev.get("event")
        if not isinstance(inner, dict):
            return
        kind = inner.get("type")
        if kind == "content_block_start":
            cb = inner.get("content_block")
            if not isinstance(cb, dict):
                cb = {}
            self.block_type = str(cb.get("type") or "")
            self.tool_name = str(cb.get("name") or "") if self.block_type == "tool_use" else ""
            if self.block_type == "tool_use":
                label = (f"Claude: preparing {self.tool_name}…"
                         if self.tool_name else "Claude: preparing tool call…")
                self._maybe_progress(label)
            elif self.block_type == "thinking":
                self._maybe_progress("Claude: thinking…")
        elif kind in ("content_block_stop", "message_stop"):
            self.block_type = ""
            self.tool_name = ""
        elif kind == "content_block_delta":
            delta = inner.get("delta")
            if not isinstance(delta, dict):
                delta = {}
            dt = delta.get("type") or ""
            if dt == "thinking_delta" or self.block_type == "thinking":
                label = "Claude: thinking…"
            elif dt == "input_json_delta" or self.block_type == "tool_use":
                label = (f"Claude: preparing {self.tool_name}…"
                         if self.tool_name else "Claude: preparing tool call…")
            elif dt == "text_delta" or self.block_type == "text":
                label = "Claude: writing response…"
            else:
                label = "Claude: working…"
            self._maybe_progress(label)
        elif kind in ("message_start", "message_delta", "ping"):
            self._maybe_progress("Claude: working…")

    def on_thinking_tokens(self, ev):
        delta = ev.get("estimated_tokens_delta", 0)
        if delta and delta > 0:
            self._maybe_progress("Claude: thinking…")

ALLOWED_TOOLS = "Read,Write,Edit,Bash,Grep,Glob"

# Windows refuses a command line past 8191 characters — cmd.exe says
# "命令行太长。" on a zh-CN build, which is what a task reported instead of
# running. An npm-installed CLI sits behind a `.cmd` shim, and when the harness
# cannot unwrap that shim (a hand-written launcher naming its target through a
# variable — the claude-code-zh-cn wrapper does exactly that) the spawn falls
# back to `cmd.exe /d /s /c "<whole command>"` and everything rides that one
# string. The prompt is by far the largest element: the assembled intent carries
# the project memory manifest, the skill bodies and the output rider, budgeted
# at 128 KiB. So past this budget it travels on stdin instead of argv, which
# `claude -p` reads when no positional prompt is given. 6000, not 8191: the
# quoting list2cmdline adds, the shim path and the resolved exe all count
# against the same limit, and the margin costs nothing.
WIN_CMDLINE_SAFE = 6000

# Linux enforces MAX_ARG_STRLEN (128 KiB on 4 KiB-page kernels) per single argv
# element. Prompts can reach 128 KiB+, so on POSIX pass prompts larger than
# 100 KiB (UTF-8 bytes) via stdin instead of risking E2BIG.
POSIX_PROMPT_ARG_SAFE = 100 * 1024

# Read-only face for unconsented remote tasks: no Bash (arbitrary shell), no
# Write/Edit (filesystem mutation), no WebFetch/WebSearch (egress). An agent
# restricted to reads can still answer "what does this code do" — the class of
# work a delegation is legitimately for without consent.
RESTRICTED_TOOLS = "Read,Grep,Glob"

# Provider statuses a round should abandon instead of riding out. Auth and
# server errors are unambiguous: retrying the same request cannot fix them,
# and the orchestrator's failover chain (or its own model injection) can
# still run the task somewhere else.
FAST_FAIL_STATUS = (401, 403, 500, 502, 503, 504)

# Rate limits (429) and Anthropic's overload signal (529) belong to the same
# class for a different reason. The CLI answers them with up to ten
# exponential-backoff retries (0.5 s doubling to ~35 s), and while it backs
# off it emits nothing but the retry note — a sustained limit therefore looks
# exactly like a wedged run, which is what the panel's silence watchdog kills
# after its limit. By then the round is dead anyway and the work is lost, so
# handing the task back early is strictly better than waiting to be killed.
RATE_LIMIT_STATUS = (429, 529)

# One attempt more than a hard error gets: a burst limit often clears inside
# the first couple of backoffs (0.5 s, 1 s, 2 s), and bailing on the first
# 429 would throw away rounds that would have passed a second later.
RATE_LIMIT_FAST_FAIL_ATTEMPT = 3


class Unsupported(Exception):
    """The CLI rejected a streaming flag — degrade to an older flag set."""


class ProviderFailure(Exception):
    """The agent CLI's model provider failed with a server or auth error."""


def _retry_status(ev):
    """Extract (display, code) from a CLI api_retry event.

    The CLI's event shape has drifted across versions: some emit a bare
    error_status, some nest it under error.status / error.message. Reading
    only error_status produced "API retry 1 (None)…" — a retry with no
    reason, which is the one thing the note exists to convey.
    """
    status = ev.get("error_status") or ev.get("status") or ""
    err = ev.get("error")
    if not status and isinstance(err, dict):
        status = err.get("status") or err.get("message") or err.get("type") or ""
    elif not status and isinstance(err, str):
        status = err
    code = status if isinstance(status, int) else None
    if code is None and status:
        try:
            code = int(str(status))
        except (TypeError, ValueError):
            code = None
    return status, code


def _fast_fail(attempt, code):
    """The ProviderFailure a retry event should abort the round with, or None.

    Shared by the one-shot stream and the session loop so the two cannot
    drift into failing on different status classes.
    """
    if code is None:
        return None
    if code in FAST_FAIL_STATUS and attempt >= 2:
        return ProviderFailure(f"api_retry error {code}: server_error")
    if code in RATE_LIMIT_STATUS and attempt >= RATE_LIMIT_FAST_FAIL_ATTEMPT:
        kind = "rate_limited" if code == 429 else "overloaded"
        return ProviderFailure(f"api_retry error {code}: {kind}")
    return None


def _partial_flag_rejected(diag):
    low = (diag or "").lower()
    return ("include-partial-messages" in low
            and ("unknown option" in low or "unrecognized" in low
                 or "invalid value" in low))


def _run_one_shot(req, model, max_turns):
    try:
        return _run_stream(req, model, req.cwd, req.timeout,
                           disable_settings=_injected(), v2=True,
                           max_turns=max_turns, partial_messages=True)
    except Unsupported as ex:
        if _partial_flag_rejected(str(ex)):
            try:
                return _run_stream(req, model, req.cwd, req.timeout,
                                   disable_settings=_injected(), v2=True,
                                   max_turns=max_turns, partial_messages=False)
            except Unsupported:
                if req.restricted:
                    return {"ok": False, "result": "claude CLI does not support required --restricted flags", "exit_code": 1}
        elif req.restricted:
            return {"ok": False, "result": "claude CLI does not support required --restricted flags", "exit_code": 1}
        # Middle tier: the CLI streams fine but lacks the v2 flags
        # (--forward-subagent-text, --permission-prompts, …). Retry the
        # stream with the v1 flag set so the event feed survives; only a
        # CLI too old for stream-json at all degrades to plain JSON.
        try:
            return _run_stream(req, model, req.cwd, req.timeout,
                               disable_settings=_injected(), v2=False,
                               max_turns=max_turns)
        except Unsupported:
            return _run_plain(_base_args(req, max_turns, v2=False),
                              model, req.cwd, req.timeout,
                              req=req, max_turns=max_turns)


def main():
    # read_request_lined keeps stdin open for session mode's turn lines; in
    # one-shot mode the first (only) line is the whole request.
    req = harness.read_request_lined()
    _ensure_git_bash()

    model = harness.selected_model(os.environ.get("CLAUDE_MODEL") or os.environ.get("ANTHROPIC_MODEL", ""))
    # Turn cap order: the task's own spec.max_turns wins, then the operator's
    # env, then the default. A task that needs a long build-test loop asks for
    # it in-band instead of inheriting a ceiling sized for a quick edit.
    max_turns = str(req.max_turns or os.environ.get("CLAUDE_MAX_TURNS", "30"))

    if req.session:
        _main_session(req, model, max_turns)
        return

    try:
        out = _run_one_shot(req, model, max_turns)
    except ProviderFailure as e:
        harness.emit(False, str(e), 1,
                     session_id=getattr(e, "session_id", "") or None)
        return
    except subprocess.TimeoutExpired:
        harness.emit(False, "claude timed out", 124)
        return
    except harness.UnsafeShimCommand as ex:
        harness.emit(False, str(ex), 126)
        return
    except FileNotFoundError:
        harness.emit(False, "claude binary not found", 127)
        return
    except (PermissionError, ValueError, OSError) as ex:
        diag, code = harness.spawn_error(ex, "claude")
        harness.emit(False, diag, code)
        return

    harness.emit(out["ok"], out["result"], out["exit_code"],
                 tokens=out.get("tokens"), cost=out.get("cost"),
                 usage=out.get("usage"), session_id=out.get("session_id"),
                 extra=out.get("extra"))


def _ensure_git_bash():
    """Claude Code on Windows shells out to Git Bash for its Bash tool.
    A daemon/session-spawned adapter does not inherit the interactive
    PATH, so the CLI dies with the generic "requires git-bash" message.
    Point CLAUDE_CODE_GIT_BASH_PATH at a discovered bash.exe instead —
    an operator-set value always wins."""
    if sys.platform != "win32" or os.environ.get("CLAUDE_CODE_GIT_BASH_PATH"):
        return
    cands = []
    git = shutil.which("git")
    if git:
        root = os.path.dirname(os.path.dirname(git))
        cands += [os.path.join(root, "bin", "bash.exe"),
                  os.path.join(root, "usr", "bin", "bash.exe")]
    for pf in (os.environ.get("ProgramFiles"),
               os.environ.get("ProgramFiles(x86)")):
        if pf:
            cands += [os.path.join(pf, "Git", "bin", "bash.exe"),
                      os.path.join(pf, "Git", "usr", "bin", "bash.exe")]
    for cand in cands:
        if os.path.isfile(cand):
            os.environ["CLAUDE_CODE_GIT_BASH_PATH"] = cand
            return


def _injected():
    """True when PANDA injected the model endpoint (credential rescue)."""
    return bool(os.environ.get("OPENPANDA_INJECTED_MODEL"))


# What the CLI may be called on PATH. The registry probes the same list, so the
# roster and the adapter agree that this CLI exists: a `claude-code`-only
# install used to pass the probe and then exit 127 at dispatch.
BINARIES = ["claude", "claude-code"]


def _binary():
    return harness.resolve_binary(BINARIES, default="claude")


def _base_args(req, max_turns, v2, prompt=True):
    """The shared argv head: prompt, turn cap, permission posture, tool face.

    v2 adds the flags only newer CLIs accept (--permission-prompts, the
    native --restricted mode); the v1 tier uses the flag set older CLIs
    already understand so a flag rejection never leaves a run unprotected.

    prompt=False drops the positional prompt: `claude -p` with no prompt
    argument reads it from stdin, which is how a prompt too large for a
    command line reaches the CLI (see WIN_CMDLINE_SAFE).
    """
    # A consented run lifts the CLI's own gate. acceptEdits auto-denies the
    # privileged operations (systemctl, writes outside the work dir) that
    # caused the review park; the operator already answered that question, so
    # re-running the identical argv would park it again with the same card
    # (issue #165). restricted still wins — consent never widens a read-only
    # run.
    perm_mode = ("bypassPermissions"
                 if req.authorized and not req.restricted else "acceptEdits")
    base = [_binary(), "-p"]
    if prompt:
        base.append(req.prompt)
    base += ["--max-turns", max_turns,
             "--permission-mode", perm_mode]
    if v2:
        # Headless runs must never park on a permission prompt: "none"
        # auto-denies anything the mode does not already allow.
        base += ["--permission-prompts", "none"]
    # restricted (unconsented remote task) narrows to a read-only face and
    # outranks tools_policy — an operator's extended choice widens THEIR
    # tasks, not a peer's unconsented one. Otherwise minimal (or unset) keeps
    # the safe file-and-shell whitelist; extended leaves the tool face
    # unrestricted so Skills / the Task (sub-agent) tool / project MCP
    # servers work under an explicit operator choice.
    if req.restricted:
        if v2:
            # --restricted is the native read-only face (command tools
            # removed, file tools confined to the work dir); --tools pins
            # the whitelist it relaxes; --strict-mcp-config drops MCP servers.
            base += ["--restricted", "--tools", RESTRICTED_TOOLS, "--strict-mcp-config"]
        else:
            base += ["--allowedTools", RESTRICTED_TOOLS]
    elif req.tools_policy != "extended":
        base += ["--allowedTools", ALLOWED_TOOLS]
    # A follow-up round resumes the agent's own session: its reasoning trail
    # survives instead of cold-starting on the bare follow-up instruction.
    if req.resume:
        base += ["--resume", req.resume]
    return base


def _v2_args(req, shed=(), partial_messages=True):
    """Request-driven flags that only newer CLIs understand.

    Everything here degrades through the v2→v1→plain ladder: an old CLI
    rejects the argv at startup, the adapter retries without these, and the
    run keeps the streaming event feed on the v1 set.

    shed names optional payloads to leave off this build of the line (see
    SHED_ORDER) — the Windows budget is spent before they all fit.
    """
    args = ["--forward-subagent-text"]
    if partial_messages:
        args.append("--include-partial-messages")
    if req.system_prompt:
        args += ["--append-system-prompt", req.system_prompt]
    if req.result_schema and "schema" not in shed:
        args += ["--json-schema", req.result_schema]
    if req.mcp_config and "mcp" not in shed and not req.restricted:
        # The panda passthrough servers ride the flag instead of a .mcp.json
        # written into the task's work dir — no repo pollution, works on
        # read-only trees.
        args += ["--mcp-config", req.mcp_config]
    if req.max_budget_usd > 0:
        args += ["--max-budget-usd", str(req.max_budget_usd)]
    if req.effort:
        args += ["--effort", req.effort]
    if fb := os.environ.get("OPENPANDA_FALLBACK_MODELS", ""):
        args += ["--fallback-model", fb]
    return args


def _deepseek_endpoint():
    """True when the injected base URL is DeepSeek's own Anthropic endpoint."""
    return "api.deepseek.com" in (os.environ.get("ANTHROPIC_BASE_URL") or "")


def _use_model_arg(model):
    """Whether the CLI is handed --model.

    The alias workaround below is DeepSeek-specific: DeepSeek's Anthropic
    endpoint maps the CLI's claude-* aliases onto its own models, so the flag
    would carry an id it does not serve. Every other injected endpoint — a
    local relay, a self-hosted gateway — wants the real model name and 404s on
    the alias, so the flag stays.
    """
    if not model:
        return False
    if not _injected():
        return True
    if not model.lower().startswith(("deepseek", "openai", "gpt")):
        return True
    return not _deepseek_endpoint()


def _stream_argv(base, req, model, disable_settings, v2, shed=(), partial_messages=True):
    cmd = base + ["--output-format", "stream-json", "--verbose"]
    if v2:
        cmd += _v2_args(req, shed, partial_messages=partial_messages)
    if disable_settings:
        # Injected-model runs strip every settings source so the user's own
        # settings.json cannot override the injected base URL or model. This
        # flag rides both stream tiers: an ancient CLI that rejects it lands
        # on plain mode, which never resends it.
        cmd += ["--setting-sources", ""]
    # Injected endpoints retain the legacy CLI alias workaround. A native
    # custom provider may explicitly support foreign model names, however;
    # its selected model must not be silently discarded.
    if _use_model_arg(model):
        cmd += ["--model", model]
    return cmd


def _prompt_to_stdin(cmd, prompt=None):
    """Whether this command line has to shed the prompt to stay spawnable.

    On Windows the entire command line is capped at ~8191 chars. On POSIX a
    single argv element is capped at MAX_ARG_STRLEN (typically 128 KiB on
    Linux), so oversized prompts also move to stdin to avoid E2BIG.
    """
    if sys.platform != "win32":
        if prompt is None:
            return False
        return len(prompt.encode("utf-8")) > POSIX_PROMPT_ARG_SAFE
    return _line_len(cmd) > WIN_CMDLINE_SAFE


# Optional payloads that ride the command line, in the order they are shed
# when it does not fit. Both have a fallback that costs the run nothing but
# fidelity: the passthrough MCP servers are best-effort (the CLI also
# discovers its own .mcp.json), and without --json-schema the orchestrator
# parses the result's text markers instead. The head — binary, permission
# flags, system prompt — has nowhere else to go, so it is never shed.
SHED_ORDER = ("mcp", "schema")

SHED_FLAGS = {"mcp": "--mcp-config", "schema": "--json-schema"}


def _line_len(cmd):
    """The length this argv occupies on a Windows command line.

    list2cmdline is the quoting cmd.exe will apply, so its output length is
    what the 8191-character ceiling actually counts — not the sum of the
    argument lengths.
    """
    return len(subprocess.list2cmdline(cmd))


def _shed_to_fit(build):
    """Build the argv, shedding optional documents until the line fits.

    build(shed) returns the argv for one shed level. Returns (cmd, shed).
    Raises ProviderFailure when even the bare head does not fit: that is a
    real command-line overflow, not an optional payload worth trading away.
    """
    cmd = build(())
    if sys.platform != "win32" or _line_len(cmd) <= WIN_CMDLINE_SAFE:
        return cmd, ()
    for i in range(1, len(SHED_ORDER) + 1):
        cmd = build(SHED_ORDER[:i])
        if _line_len(cmd) <= WIN_CMDLINE_SAFE:
            return cmd, SHED_ORDER[:i]
    raise ProviderFailure(
        "claude_code: the command line is still %d characters with every "
        "optional payload removed (limit %d) — shorten --append-system-prompt "
        "or the CLI path" % (_line_len(cmd), WIN_CMDLINE_SAFE))


def _note_shed(shed):
    """Name the dropped payloads on the progress stream.

    A run that quietly loses the structured contract (status/question arrive
    as text markers instead of parsed fields) must be explainable after the
    fact; silence here reads as "the schema was never sent".
    """
    if shed:
        harness.progress("Claude: Windows command line over budget — dropped "
                         + ", ".join(SHED_FLAGS[s] for s in shed))


def _fit_stream_argv(req, model, disable_settings, v2, max_turns, partial_messages=True):
    """The one-shot stream argv, shrunk until it is spawnable.

    Returns (cmd, prompt_input): prompt_input is the text to hand over on
    stdin, or None when the prompt stays on the command line.
    """
    def build(shed, prompt=True):
        return _stream_argv(_base_args(req, max_turns, v2, prompt=prompt),
                            req, model, disable_settings, v2, shed,
                            partial_messages=partial_messages)

    if (req.prompt or "").startswith("-"):
        cmd, shed = _shed_to_fit(lambda level: build(level, prompt=False))
        _note_shed(shed)
        return cmd, req.prompt
    cmd = build(())
    if sys.platform != "win32":
        if len((req.prompt or "").encode("utf-8")) > POSIX_PROMPT_ARG_SAFE:
            return build((), prompt=False), req.prompt
        return cmd, None
    if _line_len(cmd) <= WIN_CMDLINE_SAFE:
        return cmd, None
    # The prompt is the one element big enough to push the whole line past
    # the limit, and the one element that has a second way in. Rebuild the
    # head without it and hand it over on stdin.
    cmd, shed = _shed_to_fit(lambda level: build(level, prompt=False))
    _note_shed(shed)
    return cmd, req.prompt


def _run_stream(req, model, cwd, timeout, disable_settings=False, v2=True,
                max_turns="30", partial_messages=True):
    """Stream mode: parse event lines, emit progress + typed events, return
    the result event."""
    cmd, prompt_input = _fit_stream_argv(req, model, disable_settings, v2,
                                         max_turns, partial_messages=partial_messages)

    state = {"final": None, "saw_event": False, "session_id": ""}
    activity = _StreamActivity()

    def on_line(line):
        ev = harness.parse_json_line(line)
        if ev is None:
            return
        state["saw_event"] = True
        # Every stream-json event carries the session id (the init envelope
        # first, the result envelope last). Capturing it mid-stream is what
        # lets a timeout or provider abort still report a resumable
        # checkpoint instead of a dead end.
        sid = ev.get("session_id")
        if isinstance(sid, str) and sid and not state["session_id"]:
            state["session_id"] = sid
            # Announce the handle early: a run killed before its result
            # envelope (watchdog, stall, host hard limit) still leaves a
            # resumable checkpoint the Go side latched.
            harness.emit_event("session", id=sid)
        et = ev.get("type")
        if et == "assistant":
            _emit_assistant_events(ev)
        elif et == "user":
            _emit_user_events(ev)
        elif et == "result":
            state["final"] = ev
        elif et == "stream_event":
            activity.on_stream_event(ev)
        elif et == "system":
            subtype = ev.get("subtype")
            if subtype == "thinking_tokens":
                activity.on_thinking_tokens(ev)
            elif subtype == "api_retry":
                attempt = ev.get("attempt", 1)
                status, code = _retry_status(ev)
                detail = f" ({status})" if status else ""
                harness.progress(f"Claude: API retry {attempt}{detail}…")
                # Fast failover: abort on statuses retrying cannot fix (see
                # FAST_FAIL_STATUS / RATE_LIMIT_STATUS) so PANDA's dynamic
                # injection or fallback chain can rescue the task instead of
                # the round dying to the panel's silence watchdog.
                exc = _fast_fail(attempt, code)
                if exc is not None:
                    # The session minted so far is still resumable: report it
                    # so the orchestrator's retry continues the conversation
                    # rather than re-burning the exploration.
                    exc.session_id = state["session_id"]
                    raise exc

    returncode, err, timed_out = harness.run_stream(
        cmd, cwd=cwd, timeout=timeout, on_line=on_line, input=prompt_input)
    if timed_out:
        # A killed run that minted a session is a checkpoint, not a dead
        # end: the retry resumes it (--resume <id>) and keeps the work.
        return {"ok": False, "result": "claude timed out", "exit_code": 124,
                "session_id": state["session_id"]}

    final = state["final"]
    if final is not None:
        return _result_out(final, returncode)

    # No result event: either a flag the CLI rejected (older version) or a
    # hard failure. The flag error degrades a tier; anything else surfaces
    # the CLI's stderr.
    low = err.lower()
    if not state["saw_event"] and returncode != 0 and (
            "unknown option" in low or "unrecognized" in low
            or "invalid value" in low):
        raise Unsupported(err)
    msg = err.strip() or f"claude exited {returncode} without a result event"
    return {"ok": False, "result": msg, "exit_code": returncode or 1}


def _result_out(final, returncode):
    """Reduce the result event to the wire shape.

    structured_output (when the request carried result_schema) rides through
    verbatim under "structured"; the answer text prefers its `answer` field
    over the rendered result string. subagent_stats passes through so the
    task record reports the delegation fan-out the run actually spawned.
    """
    # Native-reported model identities are distinct from the selected
    # harness. Only names are retained; never forward credentials/settings.
    model_usage = final.get("modelUsage")
    if isinstance(model_usage, dict):
        names = sorted(k[:200] for k in model_usage if isinstance(k, str))[:16]
        if names:
            harness.emit_event("model_observed", text=json.dumps({"models": names, "source": "native_result"}, ensure_ascii=False))
    usage = _usage(final.get("usage"))
    tokens = usage["input_tokens"] + usage["output_tokens"]
    res_text = final.get("result") or ""
    structured = final.get("structured_output")
    if isinstance(structured, dict):
        ans = structured.get("answer")
        if isinstance(ans, str) and ans.strip():
            res_text = ans
    # A long partial answer does not make a turn-limit or process failure
    # successful. Preserve the checkpoint and usage, but fail closed.
    turn_limit = (final.get("subtype") == "error_max_turns"
                  or final.get("terminal_reason") == "max_turns")
    is_err = bool(final.get("is_error")) or turn_limit or returncode != 0
    if turn_limit:
        res_text = "Agent turn limit reached; task is incomplete.\n" + res_text
    # A failed run must say why. The CLI's error envelope is not obliged to
    # carry prose: a run that stops on the turn cap reports
    # subtype=error_max_turns with an empty `result`, and the orchestrator's
    # failover then records "exec failed: " with nothing after the colon — the
    # reader cannot tell a crash from a cap, and neither can the next debugger.
    # Name the cause from what the envelope does carry.
    if is_err and not res_text.strip():
        res_text = _failure_text(final, returncode)
    extra = {}
    if structured is not None:
        extra["structured"] = structured
    stats = final.get("subagent_stats")
    if isinstance(stats, dict) and any(stats.values()):
        extra["subagent_stats"] = stats
    return {
        "ok": not is_err,
        "result": res_text,
        "exit_code": 0 if not is_err else (returncode or 1),
        "tokens": tokens or None,
        "cost": final.get("total_cost_usd"),
        "usage": usage,
        "session_id": final.get("session_id") or "",
        "extra": extra or None,
    }


def _failure_text(final, returncode):
    """One line naming why a failed run produced no answer.

    The result envelope of an error carries a `subtype` and little else, and
    `result` is routinely empty for the ones that matter — the turn cap above
    all. Returning "" here is what made a capped claude_code run read as an
    unexplained substitution in the thread ("exec failed: " with no reason),
    so the shape of the failure becomes the sentence.
    """
    subtype = final.get("subtype") or final.get("terminal_reason") or ""
    if subtype in ("error_max_turns", "max_turns"):
        turns = final.get("num_turns") or final.get("max_turns") or ""
        where = " after %s turns" % turns if turns else ""
        return "claude stopped at its turn cap%s without a final answer" % where
    if subtype:
        return "claude failed: %s (exit %s)" % (subtype, returncode)
    return "claude failed without a result message (exit %s)" % returncode


def _usage(raw):
    """Normalize the result event's usage block to the wire breakdown."""
    raw = raw if isinstance(raw, dict) else {}

    def num(key):
        v = raw.get(key)
        return int(v) if isinstance(v, (int, float)) and v else 0

    return {
        "input_tokens": num("input_tokens"),
        "output_tokens": num("output_tokens"),
        "cache_read_tokens": num("cache_read_input_tokens"),
        "cache_write_tokens": num("cache_creation_input_tokens"),
    }


def _parent_id(ev):
    """The tool_use id this event's sub-agent ran under, or "".

    --forward-subagent-text marks a sub-agent's messages with the parent
    Task call's id; both the snake and camel spellings have shipped, so
    read either rather than keying on a version.
    """
    return ev.get("parent_tool_use_id") or ev.get("parentToolUseID") or ""


def _emit_context(msg):
    """Report the context footprint of the request behind one assistant message.

    input_tokens counts only the uncached part of the prompt; the cached
    prefix rides cache_read_input_tokens (already seen) and
    cache_creation_input_tokens (written this turn). Their sum is what the
    model's window held, which is the number the console's context gauge
    means. Usage is optional on the wire — a CLI too old to report it emits
    nothing, and the gauge falls back to the task's round total.
    """
    raw = msg.get("usage")
    if not isinstance(raw, dict):
        return

    def num(key):
        v = raw.get(key)
        return int(v) if isinstance(v, (int, float)) and v else 0

    tokens = (num("input_tokens") + num("cache_read_input_tokens")
              + num("cache_creation_input_tokens"))
    if tokens <= 0:
        return
    model = msg.get("model")
    harness.emit_event("context", context_tokens=tokens,
                       model=model if isinstance(model, str) else "")


def _emit_assistant_events(ev):
    """Emit typed events + progress notes for one assistant event's blocks.

    Every content block becomes a typed event for the transcript (text /
    thinking / tool_use), carrying the sub-agent parent id when the block
    ran inside a Task. Tool uses also emit the compact progress note the
    status line consumes — and a Task call gets the "subagent" kind so the
    orchestration layer records the delegation chain distinctly.
    """
    msg = ev.get("message")
    if not isinstance(msg, dict):
        return
    parent = _parent_id(ev)
    # The request that produced this message, measured the way a context
    # window measures it: uncached input plus both cache buckets. The result
    # envelope's usage is cumulative for the whole run, so it cannot answer
    # "how full is the agent's window right now" — this per-message block is
    # the only request-scoped number the CLI reports. A sub-agent's message
    # carries the parent's tool_use id and its own (separate) window, so it
    # must not overwrite the agent the thread is watching.
    if not parent:
        _emit_context(msg)
    for block in msg.get("content") or []:
        if not isinstance(block, dict):
            continue
        bt = block.get("type")
        if bt == "text":
            text = block.get("text") or ""
            if text.strip():
                harness.emit_event("text", text=text, parent=parent)
        elif bt == "thinking":
            text = block.get("thinking") or ""
            if text.strip():
                harness.emit_event("thinking", thinking=text, parent=parent)
        elif bt == "tool_use":
            name = block.get("name", "tool")
            inp = block.get("input") or {}
            harness.emit_event("tool_use", id=block.get("id") or "",
                               name=name, input=inp, parent=parent)
            arg = ""
            if isinstance(inp, dict):
                for k in ("command", "file_path", "pattern", "path", "url", "query", "description"):
                    if inp.get(k):
                        arg = str(inp[k])
                        break
            if len(arg) > 80:
                arg = arg[:79] + "…"
            note = f"{name}: {arg}" if arg else name
            harness.progress(note)


def _emit_user_events(ev):
    """Emit typed events for one user event's tool_result blocks."""
    msg = ev.get("message")
    if not isinstance(msg, dict):
        return
    parent = _parent_id(ev)
    for block in msg.get("content") or []:
        if not isinstance(block, dict) or block.get("type") != "tool_result":
            continue
        content = block.get("content")
        if isinstance(content, list):
            # [{type:"text",text:…}] → joined text
            content = "\n".join(
                str(b.get("text") or "") for b in content
                if isinstance(b, dict) and b.get("type") == "text")
        if not isinstance(content, str):
            content = json.dumps(content, ensure_ascii=False) if content else ""
        harness.emit_event("tool_result",
                           tool_use_id=block.get("tool_use_id") or "",
                           is_error=bool(block.get("is_error")),
                           content=content, parent=parent)


def _run_plain(base, model, cwd, timeout, req=None, max_turns="30"):
    """One-shot mode for older CLIs: single JSON object on stdout."""
    cmd = base + ["--output-format", "json"]
    if model and _use_model_arg(model):
        cmd += ["--model", model]
    # Same overflow rule as the stream tiers: a prompt too big for the command
    # line (or starting with '-') is delivered on stdin, which this tier already supports.
    prompt_input = None
    if req is not None and ((req.prompt or "").startswith("-") or _prompt_to_stdin(cmd, req.prompt)):
        cmd = _base_args(req, max_turns, False, prompt=False) + ["--output-format", "json"]
        if model and _use_model_arg(model):
            cmd += ["--model", model]
        prompt_input = req.prompt
    returncode, out, err = harness.run_plain(cmd, cwd=cwd, timeout=timeout,
                                             input=prompt_input, heartbeat_s=30)
    try:
        parsed = json.loads(out or "{}")
    except json.JSONDecodeError:
        return {"ok": False, "result": (err or "").strip() or "claude output not JSON",
                "exit_code": returncode or 1}
    # Tokens come from the usage block, never from num_turns (a turn is not
    # a token); CLIs too old to report usage leave the field unset.
    usage = _usage(parsed.get("usage"))
    tokens = usage["input_tokens"] + usage["output_tokens"]
    extra = {}
    if isinstance(parsed.get("structured_output"), dict):
        extra["structured"] = parsed["structured_output"]
    text = parsed.get("result") or ""
    turn_limit = (parsed.get("subtype") == "error_max_turns"
                  or parsed.get("terminal_reason") == "max_turns")
    is_err = bool(parsed.get("is_error")) or turn_limit or returncode != 0
    if turn_limit:
        text = "Agent turn limit reached; task is incomplete.\n" + text
    # Same rule as the stream path: an error envelope with no prose still owes
    # the caller a reason, or the failover reports an empty diagnosis.
    if is_err and not text.strip():
        text = _failure_text(parsed, returncode)
    return {
        "ok": not is_err,
        "result": text,
        "exit_code": 0 if not is_err else (returncode or 1),
        "tokens": tokens or None,
        "cost": parsed.get("total_cost_usd"),
        "usage": usage,
        "session_id": parsed.get("session_id") or "",
        "extra": extra or None,
    }


def _session_argv(req, model, max_turns, shed=(), partial_messages=True):
    """The session-mode head: the prompt already arrives as stdin turns.

    Kept separate from _base_args because the I/O contract differs
    (--input-format stream-json, no positional prompt), but it carries the
    same optional documents and sheds them the same way.
    """
    cmd = [_binary(), "-p",
           "--input-format", "stream-json",
           "--output-format", "stream-json", "--verbose",
           "--max-turns", max_turns,
           "--permission-mode",
           ("bypassPermissions"
            if req.authorized and not req.restricted else "acceptEdits"),
           "--permission-prompts", "none",
           "--forward-subagent-text"]
    if partial_messages:
        cmd.append("--include-partial-messages")
    if req.restricted:
        cmd += ["--restricted", "--tools", RESTRICTED_TOOLS, "--strict-mcp-config"]
    elif req.tools_policy != "extended":
        cmd += ["--allowedTools", ALLOWED_TOOLS]
    if req.system_prompt:
        cmd += ["--append-system-prompt", req.system_prompt]
    if req.result_schema and "schema" not in shed:
        cmd += ["--json-schema", req.result_schema]
    if req.mcp_config and "mcp" not in shed and not req.restricted:
        cmd += ["--mcp-config", req.mcp_config]
    if req.max_budget_usd > 0:
        cmd += ["--max-budget-usd", str(req.max_budget_usd)]
    if req.effort:
        cmd += ["--effort", req.effort]
    if fb := os.environ.get("OPENPANDA_FALLBACK_MODELS", ""):
        cmd += ["--fallback-model", fb]
    if _injected():
        cmd += ["--setting-sources", ""]
    return cmd


def _main_session(req, model, max_turns):
    """Session mode: one CLI process serves every turn over stream-json I/O.

    stdin contract after the request line: {"type":"user","text":…} per
    turn; each turn's text is forwarded as a user message and its result
    event becomes one envelope on our stdout. The first turn reuses
    req.prompt so a session request still reads as one task.
    """
    # Same Windows budget as the one-shot path. The prompt is already off the
    # line here, so only the optional documents can be shed — a session that
    # cannot start is what pushed earlier runs onto the one-shot fallback,
    # where the line was refused outright.
    def _spawn_session(partial_messages):
        try:
            def _build_session_cmd(level):
                c = _session_argv(req, model, max_turns, level,
                                  partial_messages=partial_messages)
                if req.resume:
                    c += ["--resume", req.resume]
                if _use_model_arg(model):
                    c += ["--model", model]
                return c
            cmd, shed = _shed_to_fit(_build_session_cmd)
        except ProviderFailure as e:
            harness.emit(False, str(e), 1, session_dead=True)
            return None
        _note_shed(shed)

        try:
            proc, err_chunks = harness.spawn(cmd, cwd=req.cwd)
        except harness.UnsafeShimCommand as ex:
            harness.emit(False, str(ex), 126, session_dead=True)
            return None
        except FileNotFoundError:
            harness.emit(False, "claude binary not found", 127, session_dead=True)
            return None
        except (PermissionError, ValueError, OSError) as ex:
            diag, code = harness.spawn_error(ex, "claude", cmd)
            harness.emit(False, diag, code, session_dead=True)
            return None
        return proc, err_chunks, harness.TurnDeadline(proc)

    spawned = _spawn_session(partial_messages=True)
    if spawned is None:
        return
    proc, err_chunks, deadline = spawned
    session_id = ""
    activity = _StreamActivity()
    turn_state = {"saw_event": False}

    def serve_turn(text, prompt_receipt):
        """One user message → events until this turn's result event."""
        nonlocal session_id
        activity.reset()
        turn_state["saw_event"] = False
        err_chunks.clear()
        if not harness.write_line(proc.stdin, {
                "type": "user",
                "message": {"role": "user",
                            "content": [{"type": "text", "text": text}]}}):
            err_chunks.wait_eof(0.5)
            diag = "".join(err_chunks).strip()
            return {"ok": False, "result": diag or "claude session closed",
                    "exit_code": proc.returncode or 1,
                    "session_id": session_id or "", "_dead": True}
        harness.session_prompt_delivered(prompt_receipt)
        deadline.start(req.timeout)
        final = None
        try:
            for line in proc.stdout:
                ev = harness.parse_json_line(line)
                if ev is None:
                    continue
                turn_state["saw_event"] = True
                sid = ev.get("session_id")
                if isinstance(sid, str) and sid and sid != session_id:
                    session_id = sid
                    harness.emit_event("session", id=session_id)
                et = ev.get("type")
                if et == "assistant":
                    _emit_assistant_events(ev)
                elif et == "user":
                    _emit_user_events(ev)
                elif et == "result":
                    final = ev
                    break
                elif et == "stream_event":
                    activity.on_stream_event(ev)
                elif et == "system":
                    sub = ev.get("subtype")
                    if sub == "thinking_tokens":
                        activity.on_thinking_tokens(ev)
                    elif sub == "api_retry":
                        attempt = ev.get("attempt", 1)
                        status, code = _retry_status(ev)
                        detail = f" ({status})" if status else ""
                        harness.progress(f"Claude: API retry {attempt}{detail}…")
                        exc = _fast_fail(attempt, code)
                        if exc is not None:
                            raise exc
        finally:
            deadline.cancel()
        if final is None:
            if proc.poll() is None:
                harness.kill_tree(proc)
                try:
                    proc.wait(timeout=2)
                except Exception:
                    pass
            err_chunks.wait_eof(1.0)
            harness._LIVE_PROCS.discard(proc)
            diag = "".join(err_chunks).strip()
            if deadline.expired:
                return {"ok": False,
                        "result": diag or "claude session timed out",
                        "exit_code": 124,
                        "session_id": session_id or "", "_dead": True}
            return {"ok": False,
                    "result": diag or "claude session ended without a result",
                    "exit_code": proc.returncode or 1,
                    "session_id": session_id or "", "_dead": True}
        return _result_out(final, 0)

    # Turn 0 is the request's own prompt; further turns arrive as lines.
    # A ProviderFailure ends the session with a clean error envelope — the
    # Go side falls back to a one-shot run, and an uncaught traceback here
    # would surface as "adapter session ended" instead of the real cause.
    try:
        out = serve_turn(req.prompt, req.prompt_receipt)
        if out.get("_dead") and not turn_state["saw_event"]:
            try:
                proc.stdin.close()
            except OSError:
                pass
            try:
                proc.wait(timeout=2)
            except Exception:
                harness.kill_tree(proc)
                try:
                    proc.wait(timeout=2)
                except Exception:
                    pass
            err_chunks.wait_eof(1.0)
            diag = "".join(err_chunks).strip() or out.get("result") or ""
            if _partial_flag_rejected(diag):
                harness._LIVE_PROCS.discard(proc)
                spawned = _spawn_session(partial_messages=False)
                if spawned is None:
                    return
                proc, err_chunks, deadline = spawned
                out = serve_turn(req.prompt, req.prompt_receipt)
        _emit_turn_result(out)
        if not out.get("_dead"):
            for msg in harness.read_turn_lines():
                text = msg.get("text") or ""
                if not text.strip():
                    _emit_turn_result({"ok": False, "result": "empty turn text", "exit_code": 2})
                    continue
                out = serve_turn(text, msg.get("prompt_receipt"))
                _emit_turn_result(out)
                if out.get("_dead"):
                    break
    except ProviderFailure as e:
        # The CLI may still be mid-retry — don't let it outlive the session.
        harness.kill_tree(proc)
        try:
            proc.wait(timeout=5)
        except Exception:
            pass
        harness._LIVE_PROCS.discard(proc)
        harness.emit(False, str(e), 1, session_dead=True, session_id=session_id or None)
    try:
        proc.stdin.close()
    except OSError:
        pass
    try:
        proc.wait(timeout=10)
    except subprocess.TimeoutExpired:
        harness.kill_tree(proc)
        try:
            proc.wait(timeout=5)
        except Exception:
            pass
    harness._LIVE_PROCS.discard(proc)


def _emit_turn_result(out):
    """One session turn's envelope on stdout; the "_dead" marker is internal.

    A session-ending turn carries session_dead on the wire: the Go side's
    one-shot fallback must key on the declared verdict — the process-exit
    marker races this envelope when the adapter kills the CLI on its way
    out, so reporting it in-band makes the fallback deterministic.
    """
    dead = out.pop("_dead", False)
    harness.emit(out["ok"], out["result"], out["exit_code"],
                 tokens=out.get("tokens"), cost=out.get("cost"),
                 usage=out.get("usage"), session_id=out.get("session_id"),
                 extra=out.get("extra"), session_dead=dead)
    out["_dead"] = dead


if __name__ == "__main__":
    main()
