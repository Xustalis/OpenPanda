// SPDX-License-Identifier: AGPL-3.0-or-later

// Package defense implements the task-loop defense chain (docs/design/execution-and-defense.md) and
// the permission model (docs/design/execution-and-defense.md). MVP scope is the deterministic layer:
// command-tier classification and authorization gating. The adversarial model
// review and upper-layer judgment (docs/design/execution-and-defense.md) are later phases.
package defense

import (
	"errors"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Command tiers (docs/design/execution-and-defense.md). Tier 1 operations are reversible and may be
// auto-approved; Tier 2 operations are irreversible and require explicit user
// authorization before execution.
const (
	TierReversible   = 1
	TierIrreversible = 2
)

// Permission modes — the per-conversation answer to "how much may this thread
// do without asking". They sit above the tier model: the tier decides what an
// operation *is*, the mode decides what may run unseen.
//
//	ModeAuto    reversible operations run; irreversible ones ask. The default.
//	ModeManual  every state-changing operation asks, however cheap. Reads and
//	            answering stay free, so a conversation remains useful.
//	ModeEdits   file edits are accepted without asking; shell commands follow
//	            the auto rules. This is what an agent CLI's own "accept edits"
//	            switch already does, stated as a conversation policy.
//	ModePlan    nothing changes: agents run with the read-only tool face and
//	            native commands are held for a foreground answer.
//	ModeBypass  nothing asks, irreversible operations included. Audited.
const (
	ModeAuto   = "auto"
	ModeManual = "manual"
	ModeEdits  = "edits"
	ModePlan   = "plan"
	ModeBypass = "bypass"
)

// NormalizeMode maps an unknown or empty mode to ModeAuto. A mode is a
// tightening policy, so an unrecognized value must never grant more than the
// default — but it must not refuse the ask either, which is why this is a
// fallback rather than an error.
func NormalizeMode(mode string) string {
	switch mode {
	case ModeAuto, ModeManual, ModeEdits, ModePlan, ModeBypass:
		return mode
	default:
		return ModeAuto
	}
}

// ValidMode reports whether mode names a known policy. Used by setters that
// must reject a typo instead of silently falling back to auto.
func ValidMode(mode string) bool {
	switch mode {
	case ModeAuto, ModeManual, ModeEdits, ModePlan, ModeBypass:
		return true
	}
	return false
}

// ErrNotAuthorized reports a Tier-2 command executed without authorization.
var ErrNotAuthorized = errors.New("defense: tier-2 command requires authorization")

// Authorize decides whether a command at the given tier may run. Tier 1 always
// passes; Tier 2 passes only when the caller supplies explicit authorization.
// A zero/unknown/negative tier is treated as Tier 2 (fail-closed): an
// unclassified command must not run by omission.
func Authorize(tier int, authorized bool) error {
	if tier != TierReversible && !authorized {
		return ErrNotAuthorized
	}
	return nil
}

// TierFromCommand infers a tier from a command and its args. Privilege-
// escalating or destructive verbs default to Tier 2; everything else is
// Tier 1.
//
// Note what this is relative to a capability card: the *floor* under the
// card's declared tier, not a fallback for a missing one. commander.Route
// takes the higher of the two, so a card may mark an ordinary command as
// irreversible but may not mark a destructive one as safe.
//
// The inference unwraps the common forms that first-word matching would
// otherwise miss: "sudo"/"doas"/"su" force Tier 2 on their own, and an
// interpreter invoked with a code flag ("bash -c", "sh -c", "python -c", …)
// is judged by the code it runs rather than by the interpreter's name.
func TierFromCommand(command string, args ...string) int {
	command = normalizeCommand(command)
	if irreversibleVerbs[command] {
		return TierIrreversible
	}
	// Filesystem builders ship as one binary per filesystem — mkfs.ext4,
	// mkfs.vfat, newfs_hfs, newfs_msdos — so the family prefix is the verb. A
	// table keyed on "mkfs" alone never matched the name anyone actually runs.
	if strings.HasPrefix(command, "mkfs.") || strings.HasPrefix(command, "newfs_") {
		return TierIrreversible
	}
	// A command that is routine for most subcommands but irreversible for a
	// few — `systemctl restart` versus `systemctl poweroff` — gates on the
	// subcommand its arguments carry.
	if subs := irreversibleSubVerbs[command]; subs != nil {
		if pos := positionalArgs(command, args); len(pos) > 0 && subs[pos[0]] {
			return TierIrreversible
		}
	}
	// find's exec clauses run an embedded command whose payload sits between
	// the flag and its ';'/'+' terminator. Locate and classify the payload —
	// nothing downstream re-checks the processes find spawns, so a bare
	// "find … -exec rm" used to sail through as Tier 1.
	if command == "find" {
		for _, payload := range findExecPayloads(args) {
			if len(payload) > 0 && TierFromCommand(payload[0], payload[1:]...) == TierIrreversible {
				return TierIrreversible
			}
		}
	}
	// Pass-through wrappers run a later argument as the real command (env VAR=x
	// cmd, timeout 5 cmd, busybox cmd, …). Classify the inner command, not the
	// wrapper's name, so a destructive payload cannot hide behind the wrapper.
	if passThroughVerbs[command] {
		// env -S/--split-string is special (P1-12): its value is not a flag
		// argument to skip but a command line to split and classify. Treating
		// it as a skipped value let `env -S "rm -rf /"` unwrap to nothing and
		// auto-pass as Tier 1.
		if command == "env" {
			if inner, innerArgs, ok := unwrapEnvSplitString(args); ok {
				return TierFromCommand(inner, innerArgs...)
			}
		}
		if inner, innerArgs := unwrapPassThrough(command, args); inner != "" {
			return TierFromCommand(inner, innerArgs...)
		}
		return TierReversible
	}
	if flags, ok := interpreterCodeFlags[command]; ok {
		// An encoded program cannot be read, so it is graded by what it could
		// hold. Checked before codeArg because the value that would return is the
		// base64 blob itself, which scans clean.
		if (command == "powershell" || command == "pwsh") && hasEncodedCodeFlag(args) {
			return TierIrreversible
		}
		if codes := codeArgs(flags, args); len(codes) > 0 {
			for _, code := range codes {
				if codeEscalates(code) {
					return TierIrreversible
				}
			}
		} else if pos := firstPositionalFor(command, args); pos != "" {
			// No code flag, but a positional argument. For awk and friends that
			// argument *is* the program, so scan it; for a shell it is a script
			// path, which scans clean and stays Tier 1.
			//
			// This used to fail closed on the mere presence of a positional,
			// which made every `bash scripts/build.sh` an approval prompt. A
			// script path is not evidence of irreversibility, and treating it as
			// evidence is what stopped a node from running its own build.
			if codeEscalates(pos) {
				return TierIrreversible
			}
		}
	}
	// Wrappers whose payload cannot be located positionally (flock takes a lock
	// file first, watch/time take a whole command line, script/runuser take code
	// behind -c). Rather than guess which argument is the command, judge the
	// joined argv the way interpreter code is judged.
	if opaqueWrappers[command] && len(args) > 0 {
		if codeEscalates(strings.Join(args, " ")) {
			return TierIrreversible
		}
	}
	// Commands that are Tier 1 with ordinary arguments and irreversible in one
	// specific form (git push --force, rsync --delete, sed -i).
	if risk := commandArgRisks[command]; risk != nil && risk(args) {
		return TierIrreversible
	}
	return TierReversible
}

// isDiscardPath reports whether an output target writes nothing that persists:
// the null device, or stdout ("-"). These are the reachability-probe spellings
// (`curl -s -o /dev/null url`, `wget -qO- url`), which must not prompt.
func isDiscardPath(target string) bool {
	return target == "/dev/null" || target == "-"
}

// downloadWritesFile reports whether a curl/wget argument list saves the
// download to a path rather than writing stdout.
//
// A fetched-to-stdout URL is Tier 1: piping it into a shell is already gated by
// the opacity patterns (`| sh` and friends), and everything else a plain fetch
// does is read-only. A download written to a path is different — the bytes land
// somewhere this classifier never sees, and the common next step is to run that
// path (`curl -o x …; bash x` used to grade Tier 1 end to end because neither
// half names an irreversible verb). That is the same opacity the encoded-code
// patterns fail closed on, so it fails closed too.
//
// Flag spellings covered, per tool: curl's -o (separated, attached `-ofile`,
// or clustered `-sLo file`), --output, -O/--remote-name (the file is named
// after the URL, so there is no target to inspect — always a write); wget's -O
// and --output-document. No other short flag of either tool carries the letter
// o, so any single-dash cluster containing it is a write form; wget's lowercase
// -o (a log file) matches too, which is a false positive in the fail-closed
// direction and rare enough to keep.
func downloadWritesFile(args []string) bool {
	for i := 0; i < len(args); i++ {
		lower := strings.ToLower(args[i])
		if !strings.HasPrefix(lower, "-") || lower == "-" {
			continue
		}
		switch {
		case lower == "--output" || lower == "--output-document":
			// Separated value (--output FILE) — or an "=" spelling that the
			// code-path tokenizer has already split into two tokens.
			if i+1 < len(args) && !isDiscardPath(strings.ToLower(args[i+1])) {
				return true
			}
		case strings.HasPrefix(lower, "--output=") || strings.HasPrefix(lower, "--output-document="):
			if !isDiscardPath(lower[strings.IndexByte(lower, '=')+1:]) {
				return true
			}
		case lower == "--remote-name" || lower == "--remote-name-all":
			return true
		}
		if strings.HasPrefix(lower, "--") {
			continue
		}
		// Short cluster. The value is whatever follows the o in the same token
		// ("-ofile", "-O-" for stdout), else the next argument ("-o file",
		// "-sLo file" — and for curl's -O the next argument is the URL, but a
		// remote-named file is written either way, so gating on it is right).
		pos := strings.IndexByte(lower, 'o')
		if pos < 0 {
			continue
		}
		if pos+1 < len(lower) {
			if !isDiscardPath(lower[pos+1:]) {
				return true
			}
			continue
		}
		if i+1 < len(args) && !isDiscardPath(strings.ToLower(args[i+1])) {
			return true
		}
	}
	return false
}

// codeDownloads reports whether shell code contains a downloader invocation
// (curl/wget, PowerShell's iwr/Invoke-WebRequest) in a form that saves its
// bytes to a path — the code-scan counterpart of downloadWritesFile, so
// `bash -c "curl -o x …; bash x"` grades Tier 2 the same way the top-level
// `curl -o x …` does. Token granularity matches the rest of codeEscalates:
// quotes and "=" have already been split out, which is why the separated and
// attached --output spellings converge.
func codeDownloads(lower string) bool {
	toks := codeTokens(lower)
	for i, tok := range toks {
		if isFetchVerb(tok) {
			if downloadWritesFile(toks[i+1:]) {
				return true
			}
		}
	}
	return false
}

// fetchVerbs names the downloaders a shell reaches for. Both the flag-shaped
// scanner (codeDownloads) and the write-sink checks key on this set; the
// PowerShell spellings are included so a Windows node is gated like a POSIX
// one (iwr is the alias Invoke-WebRequest ships with).
var fetchVerbs = map[string]bool{
	"curl": true, "wget": true, "iwr": true, "invoke-webrequest": true,
}

// isFetchVerb reports whether a token names a downloader. Path-qualified and
// ".exe"-suffixed spellings resolve to the same verb (/usr/bin/curl,
// curl.exe), matching normalizeCommand's treatment of executables.
func isFetchVerb(word string) bool {
	if i := strings.LastIndexAny(word, `/\`); i >= 0 {
		word = word[i+1:]
	}
	return fetchVerbs[strings.TrimSuffix(word, ".exe")]
}

// commandPrefixWords are words that keep the next word in command position
// without being the command themselves: privilege/runner wrappers and the
// shell keywords that open a statement body. The pass-through table is
// consulted too (env, nohup, timeout, xargs, …).
var commandPrefixWords = map[string]bool{
	"sudo": true, "doas": true, "runas": true, "exec": true,
	"then": true, "do": true, "else": true, "elif": true,
}

// isShellWordChar reports whether c can sit inside a word the way a shell or
// a path spells it. Quotes, `$` and `=` are deliberately excluded: they are
// separators or variable syntax, never part of a verb.
func isShellWordChar(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	case c == '_', c == '-', c == '.', c == '/', c == '\\':
		return true
	}
	return false
}

// hasFetchCommand reports whether code invokes a downloader where a shell
// would run a command — at the start of the line, behind a pipe/semicolon/&&,
// behind a subshell opener or a quote (the spelling interpreter code uses to
// hand a command line to exec/system), or behind a wrapper word. A downloader
// name appearing as data (`grep curl notes.txt`) is not an invocation, and
// gating it would make ordinary search-and-report work ask for approval.
func hasFetchCommand(lower string) bool {
	for i := 0; i < len(lower); {
		if !isShellWordChar(lower[i]) {
			i++
			continue
		}
		start := i
		for i < len(lower) && isShellWordChar(lower[i]) {
			i++
		}
		if isFetchVerb(lower[start:i]) && atCommandPosition(lower, start) {
			return true
		}
	}
	return false
}

// atCommandPosition reports whether the word starting at i sits where a shell
// would expect a command. Everything between the word and the nearest
// statement boundary (`;`, `|`, `&&`, a subshell opener, a quote, a newline)
// must be a word that runs the next one — a wrapper (sudo, env, timeout…), a
// flag, a bare duration, or a VAR=value assignment. Anything else (`grep`,
// `echo`) makes the word an argument, not an invocation.
func atCommandPosition(s string, i int) bool {
	prefix := s[statementStart(s, i):i]
	for _, field := range strings.FieldsFunc(prefix, func(r rune) bool {
		return !(isShellWordChar(byte(r)) || r == '=')
	}) {
		if p := strings.LastIndexAny(field, `/\`); p >= 0 {
			field = field[p+1:]
		}
		switch {
		case passThroughVerbs[field], commandPrefixWords[field]:
		case strings.HasPrefix(field, "-"):
		case field[0] >= '0' && field[0] <= '9':
		case strings.Contains(field, "="):
		default:
			return false
		}
	}
	return true
}

// statementStart returns the offset just past the last statement boundary
// before i, or 0 when there is none. Quotes are boundaries because that is
// how interpreter code hands a command line to exec/system; a downloader
// inside the string is still the command that will run.
func statementStart(s string, i int) int {
	for k := i - 1; k >= 0; k-- {
		switch s[k] {
		case ';', '|', '&', '(', '`', '{', '\n', '\r', '"', '\'':
			return k + 1
		}
	}
	return 0
}

// codeFileWrites reports whether shell code contains a redirection that lands
// bytes in a file rather than on a discard target — the redirect counterpart
// of downloadWritesFile, so `curl url > path` writes the same opaque bytes
// `curl -o path` does even though the flag-shaped scanner never sees a `-o`.
//
// The scan is deliberately narrow. Only `>` spellings count, and only in
// combination with a fetch (see codeEscalates), so `make > build.log` stays
// ordinary build noise. Non-shell spellings (`->` type hints, `=>` arrow
// functions, `>=` comparisons) are skipped so interpreter code does not read
// as a redirect; `>&2`/`2>&1` are file-descriptor dups, not writes; `2>file`
// is stderr — diagnostics, not the fetched bytes — and stays Tier 1.
func codeFileWrites(lower string) bool {
	for i := 0; i < len(lower); i++ {
		if lower[i] != '>' {
			continue
		}
		if i > 0 {
			switch lower[i-1] {
			case '-', '=', '<', '>':
				continue
			}
			if lower[i-1] == '2' && (i < 2 || strings.ContainsRune(" \t;|&(`", rune(lower[i-2]))) {
				continue
			}
		}
		j := i + 1
		for j < len(lower) && (lower[j] == '>' || lower[j] == '|') {
			j++
		}
		for j < len(lower) && (lower[j] == ' ' || lower[j] == '\t') {
			j++
		}
		if j < len(lower) && lower[j] == '&' {
			k := j + 1
			if k >= len(lower) || lower[k] == '-' || (lower[k] >= '0' && lower[k] <= '9') {
				continue // ">&2" / ">&-" dup or close a descriptor
			}
			j++ // ">& file" writes both streams into the file
			for j < len(lower) && (lower[j] == ' ' || lower[j] == '\t') {
				j++
			}
		}
		if j >= len(lower) {
			continue
		}
		switch lower[j] {
		case '=', '&':
			continue // a comparison, or a dup spelled with spaces
		case '"', '\'':
			q := lower[j]
			j++
			start := j
			for j < len(lower) && lower[j] != q {
				j++
			}
			if target := lower[start:j]; target != "" && !isCodeDiscardPath(target) {
				return true
			}
			continue
		}
		start := j
		for j < len(lower) && !strings.ContainsRune(" \t\n\r;|&<>()\"'`", rune(lower[j])) {
			j++
		}
		if target := lower[start:j]; target != "" && !isCodeDiscardPath(target) {
			return true
		}
	}
	return false
}

// isCodeDiscardPath extends isDiscardPath with the spellings a redirect can
// name instead of a file: the Windows null device, the controlling terminal,
// and PowerShell's $null.
func isCodeDiscardPath(target string) bool {
	if isDiscardPath(target) {
		return true
	}
	switch target {
	case "/dev/tty", "/dev/stdout", "/dev/stderr", "/dev/console", "nul", "nul:", "$null":
		return true
	}
	return strings.HasPrefix(target, "/dev/fd/")
}

// processSubstitutionFetch reports whether code runs fetched bytes through
// process substitution — `bash <(curl …)`, `source <(wget -qO- …)` — the
// spelling that executes a remote program without ever naming a path the
// classifier could gate. Only the substitution itself is checked (a diff of
// two local `ls` outputs stays Tier 1), and only when its first word is a
// downloader.
func processSubstitutionFetch(lower string) bool {
	for i := 0; i+1 < len(lower); i++ {
		if lower[i] != '<' && lower[i] != '>' {
			continue
		}
		if lower[i+1] != '(' {
			continue
		}
		j := i + 2
		for j < len(lower) && (lower[j] == ' ' || lower[j] == '\t') {
			j++
		}
		k := j
		for k < len(lower) && isShellWordChar(lower[k]) {
			k++
		}
		if k > j && isFetchVerb(lower[j:k]) {
			return true
		}
	}
	return false
}

// pipelineSinks are commands that copy their stdin into a file: tee, and the
// PowerShell cmdlets with the same shape.
var pipelineSinks = map[string]bool{
	"tee": true, "out-file": true, "set-content": true, "add-content": true,
}

// pipelineSinkWrites reports whether code pipes output into a file-writing
// sink — `curl url | tee path` lands the same opaque bytes `curl -o path`
// does. The sink must sit directly behind a pipe and be followed by a real
// file operand: a bare `| tee` writes only to the console and stays Tier 1.
func pipelineSinkWrites(lower string) bool {
	for i := 0; i < len(lower); {
		if !isShellWordChar(lower[i]) {
			i++
			continue
		}
		start := i
		for i < len(lower) && isShellWordChar(lower[i]) {
			i++
		}
		if !pipelineSinks[lower[start:i]] {
			continue
		}
		k := start - 1
		for k >= 0 && (lower[k] == ' ' || lower[k] == '\t') {
			k--
		}
		if k >= 0 && lower[k] == '|' && sinkWritesFile(lower[i:]) {
			return true
		}
	}
	return false
}

// sinkWritesFile reads a sink command's operand list up to the next shell
// separator and reports whether a file operand is present: flags are skipped
// (`tee -a path`), a bare sink is not a write, and the discard targets are
// not files.
func sinkWritesFile(rest string) bool {
	for i := 0; i < len(rest); {
		for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t') {
			i++
		}
		if i >= len(rest) || isShellSeparator(rest[i]) {
			return false
		}
		start := i
		for i < len(rest) && rest[i] != ' ' && rest[i] != '\t' && !isShellSeparator(rest[i]) {
			i++
		}
		if tok := rest[start:i]; !strings.HasPrefix(tok, "-") {
			return !isCodeDiscardPath(tok)
		}
	}
	return false
}

// isShellSeparator reports whether c ends a command's operand list.
func isShellSeparator(c byte) bool {
	switch c {
	case ';', '|', '&', '<', '>', '`', '\n', '\r':
		return true
	}
	return false
}

// fetchWriteCombo reports whether one statement contains both a downloader
// invocation and a file write sink. Pairing them per statement keeps
// `curl -s http://x; make > build.log` — two unrelated statements — Tier 1,
// while `curl http://x > /tmp/x` and `curl http://x | tee /tmp/x` still gate:
// the fetched bytes land on disk, where nothing downstream re-checks them.
func fetchWriteCombo(lower string) bool {
	for _, seg := range codeSegments(lower) {
		if hasFetchCommand(seg) && (codeFileWrites(seg) || pipelineSinkWrites(seg)) {
			return true
		}
	}
	return false
}

// codeSegments splits code at statement boundaries — `;`, `&&`, `||`, and
// newlines. Pipelines stay whole because a sink behind `|` belongs to the
// statement the fetch is in; a bare `&` (backgrounding) is rare enough in
// delegated commands that leaving it unsplit only errs toward gating.
func codeSegments(lower string) []string {
	var out []string
	start := 0
	for i := 0; i < len(lower); i++ {
		switch lower[i] {
		case ';', '\n', '\r':
			out = append(out, lower[start:i])
			start = i + 1
		case '&', '|':
			if i+1 < len(lower) && lower[i+1] == lower[i] {
				out = append(out, lower[start:i])
				i++
				start = i + 1
			}
		}
	}
	return append(out, lower[start:])
}

// hasEncodedCodeFlag reports whether PowerShell was handed a base64-encoded
// program (-e, -ec, -en, -enc, -EncodedCommand and its prefixes). Matched
// case-insensitively and only called for powershell/pwsh so -e on perl/node/
// ruby/mysql continues to scan as inline code.
func hasEncodedCodeFlag(args []string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, "-") || strings.HasPrefix(a, "/") {
			t := strings.ToLower(strings.TrimLeft(a, "-/"))
			if t == "e" || t == "ec" || t == "en" || strings.HasPrefix(t, "enc") {
				return true
			}
		}
	}
	return false
}

// irreversibleVerbs are the command names that cannot be undone, and are the
// only names that classify as Tier 2 on their own.
//
// The policy this table encodes: **Tier 2 is for an irreversible loss of data or
// of the machine's availability — something no later command can put back.**
// Everything else is Tier 1 and runs unattended, because a node that has to ask
// before it can copy a file, install a dependency or restart a service cannot do
// the work it exists to do. That is the whole point of the scheduler.
//
// It used to be a ~90-entry "destructive" table that graded cp, mv, chmod, kill,
// curl, wget, make, ssh, mount, systemctl, every package manager and every
// container/infra CLI as Tier 2. All of those are recoverable — you can delete a
// downloaded file, uninstall a package, restart a service — so all of them now
// pass. What is left is deletion, disk/partition/firmware, power state, and
// privilege escalation (which is a blank cheque for all three).
//
// The table stays cross-platform: a Windows node is a first-class executor here,
// and `del /f /s /q` destroys exactly as much as `rm -rf`. codeEscalates scans
// interpreter code against this same table, so the classification of a verb is
// the same whether it is the command or is buried in `cmd /c "…"`.
//
// Anything a particular node wants gated beyond this list says so in its
// capability card: an explicit `tier: 2` on a native ability always wins over
// this inference.
var irreversibleVerbs = map[string]bool{
	// Privilege escalation: whatever follows can do everything below.
	"sudo": true, "su": true, "doas": true, "runas": true,
	// Data destruction. rm/dd overwrite or unlink; shred and truncate destroy
	// contents in place with no copy left anywhere.
	"rm": true, "dd": true, "shred": true, "truncate": true,
	// Filesystem creation wipes whatever the target held.
	"mkfs": true, "mkswap": true, "newfs": true,
	// Disk, partition and firmware level state: a mistake here can leave the
	// machine unable to boot, which no later command can fix from inside it.
	"fdisk": true, "parted": true, "sfdisk": true, "swapoff": true,
	"diskutil": true, "hdiutil": true, "tmutil": true, "asr": true,
	// killall5 is the shutdown-script spelling of "kill every process", which
	// takes the machine's availability with it. killall/pkill BY NAME stay
	// Tier 1 — a killed worker can be restarted — and only their init/all
	// forms gate (see killsInitOrEverything).
	"killall5": true,
	// Power state: the task's own machine stops answering. loginctl terminates
	// sessions and powers off through the same seat; busctl reaches every
	// method on the system bus, including the power verbs — neither has a
	// safe-subcommand list worth the evasion surface, so both gate wholesale.
	"shutdown": true, "reboot": true, "poweroff": true, "halt": true,
	"loginctl": true, "busctl": true,
	// Windows equivalents of everything above. cmd builtins are not reachable as
	// executables, but codeEscalates scans `cmd /c "…"` against this table, so
	// listing them is what classifies the payload.
	"del": true, "erase": true, "rd": true, "rmdir": true,
	"format": true, "diskpart": true, "bcdedit": true,
	"vssadmin": true, "cipher": true, "fsutil": true,
	// Block-level erasure siblings of mkfs/dd: these rewrite a device's
	// signatures or discard its blocks outright, which is the same "no copy
	// left anywhere" the data-destruction entries encode.
	"wipefs": true, "blkdiscard": true, "sg_format": true,
	// LVM removal/shrink destroys the volume's contents regardless of the
	// filesystem inside it.
	"lvremove": true, "vgremove": true, "pvremove": true, "lvreduce": true,
	"lvresize": true,
	// Privilege-boundary tools the plain "sudo" row misses: sudoedit edits as
	// root; run0 and pkexec are the systemd/polkit privilege execs; nsenter
	// steps into another container's namespaces — the canonical escape verb.
	"sudoedit": true, "run0": true, "pkexec": true, "nsenter": true,
}

// irreversibleSubVerbs gates a command only when its subcommand is one of the
// listed verbs: `systemctl restart` is routine node work, but `systemctl
// poweroff`/`halt`/`kexec` stops the machine the task is running on, which is
// exactly the power-state loss the verb table exists to catch. Checked with
// the flags stripped (positionalArgs), so "systemctl --now poweroff" resolves
// the same as "systemctl poweroff".
var irreversibleSubVerbs = map[string]map[string]bool{
	// Everything that drops the node's own availability or power state:
	// a machine that is rebooting, suspended or booted into firmware stops
	// answering exactly like one that is powered off. "isolate" switches the
	// runlevel, which kills the sessions (incl. the network) the mesh rides on.
	"systemctl": {"poweroff": true, "halt": true, "kexec": true, "reboot": true,
		"soft-reboot": true, "suspend": true, "hibernate": true,
		"hybrid-sleep": true, "suspend-then-hibernate": true,
		"firmware-setup": true, "isolate": true},
}

// subVerbValueFlags lists, per gated command, the option spellings that consume
// the next argument. That argument is the option's value — `systemctl --signal
// halt restart` restarts a unit and never touches the machine — so it must be
// skipped, not mistaken for the subcommand.
var subVerbValueFlags = map[string][]string{
	"systemctl": {
		"--signal", "-s", "--host", "-H", "--machine", "-M", "--root",
		"--image", "--image-policy", "--unit", "-u", "--type", "-t",
		"--state", "--property", "-p", "--value", "--job-mode", "--kill-what",
		"--kill-whom", "--preset-mode", "--message", "--with-dependencies",
		"--boot-loader-entry", "--boot-loader-menu", "--firmware-setup",
		"--timestamp",
	},
	// These lists exist so a dedicated arg-risk scanner can tell a flag's
	// value apart from the subcommand that decides the tier.
	"docker":  {"-H", "--host", "--config", "--context", "-l", "--log-level", "--tlscacert", "--tlscert", "--tlskey"},
	"podman":  {"--connection", "-c", "--url", "--identity", "-i", "--log-level", "--storage-driver", "--root"},
	"nerdctl": {"-H", "--host", "--namespace", "-n", "--snapshotter", "--address", "-a"},
	"kubectl": {"-n", "--namespace", "--context", "--kubeconfig", "-s", "--server", "--as", "--as-group", "--as-uid", "--token", "--user", "--cluster", "-l", "--selector", "--field-selector", "-o", "--output", "--sort-by", "-f", "--filename", "-k", "--kustomize", "--for", "--timeout", "--container", "-c"},
	"oc":      {"-n", "--namespace", "--context", "--kubeconfig", "-s", "--server", "--as", "--token", "--user", "--cluster", "-l", "--selector", "-o", "--output", "-f", "--filename"},
	"helm":    {"-n", "--namespace", "--kubeconfig", "--kube-context", "--repo", "--registry-config", "--kube-apiserver", "--kube-token", "--kube-as-user", "--kube-as-group"},
	"pulumi":  {"-C", "--cwd", "--stack", "-s", "--config-file", "--secrets-provider"},
	"zfs":     {"-o", "-t", "-s", "-d"},
	"zpool":   {"-o", "-t", "-d"},
	"ip":      {"-f", "-o", "-s", "-4", "-6", "-br", "-brief", "-j", "-json"},
}

// positionalArgs returns the arguments that are not flags and not the value of
// a value-taking flag — the subcommand first, then whatever follows it (unit
// names, for systemctl). "--flag=value" spellings are not arguments at all, so
// they drop out for free. A bare "--" is itself skipped; the argument after it
// is still a value positionally, which is the reading `systemctl -- poweroff`
// needs (the verb is gated either way).
func positionalArgs(command string, args []string) []string {
	valueFlags := subVerbValueFlags[command]
	out := make([]string, 0, 2)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "" || a == "--" {
			continue
		}
		if a[0] == '-' {
			if !strings.Contains(a, "=") && takesValue(a, valueFlags) && i+1 < len(args) {
				i++ // skip the flag's value argument
			}
			continue
		}
		out = append(out, a)
	}
	return out
}

// interpreterCodeFlags maps an interpreter executable to the flags that mean
// "the next argument is a program to execute". Such a wrapper runs arbitrary
// code, so its tier is decided by scanning that code rather than by the
// interpreter's name.
//
// Several interpreters accept more than one spelling (pwsh takes -Command and
// -c; cmd takes /c and /k), which is why the value is a list: matching only the
// canonical flag would let the other spelling through unscanned.
var interpreterCodeFlags = map[string][]string{
	"bash": {"-c"}, "sh": {"-c"}, "zsh": {"-c"}, "dash": {"-c"},
	"ksh": {"-c"}, "fish": {"-c"}, "csh": {"-c"}, "tcsh": {"-c"},
	"python": {"-c"}, "python2": {"-c"}, "python3": {"-c"},
	"perl": {"-e"}, "ruby": {"-e"}, "node": {"-e", "-p", "--eval"},
	"nodejs": {"-e"}, "deno": {"-e"}, "php": {"-r"},
	"lua": {"-e"}, "luajit": {"-e"}, "tclsh": {"-c"},
	"rscript": {"-e"}, "julia": {"-e"}, "groovy": {"-e"},
	// awk's program is its first positional argument, so the positional scan in
	// TierFromCommand is what classifies `awk 'BEGIN{system("…")}'`; -f names a
	// program file instead.
	"awk": {"-f"}, "gawk": {"-f"}, "mawk": {"-f"},
	// macOS: osascript -e runs AppleScript, which reaches the shell through
	// `do shell script`.
	"osascript": {"-e"},
	// Windows shells. normalizeCommand has already stripped ".exe", and codeArg
	// matches flags case-insensitively, so -Command and -command both scan.
	"powershell": {"-Command", "-EncodedCommand", "-File", "-c"},
	"pwsh":       {"-Command", "-EncodedCommand", "-File", "-c"},
	"cmd":        {"/c", "/k"},
	// Database client shells: -c/-e/--eval run a statement string, which is
	// code for exactly the same reason interpreter code is. codeEscalates
	// reads the statement against the SQL/document patterns.
	"psql":    {"-c", "--command"},
	"mysql":   {"-e", "--execute"},
	"mariadb": {"-e", "--execute"},
	"mongosh": {"--eval"},
	"mongo":   {"--eval"},
}

// opaqueWrappers run a command that cannot be located by position: flock takes
// a lock file before the command, watch/time take a whole command line, script
// and runuser hide it behind -c. The joined argv is judged as interpreter code
// instead of guessing which token is the payload.
var opaqueWrappers = map[string]bool{
	"flock": true, "watch": true, "time": true, "script": true,
	"runuser": true, "taskset": true, "chrt": true, "setarch": true,
	// parallel's command arrives as ONE string argument ("parallel 'rm -rf /'
	// ::: files"), so positional unwrapping would hand the whole string to a
	// verb table that matches on the executable name only — scanning the
	// joined argv is what catches it.
	"parallel": true,
}

// commandArgRisks are per-command argument scanners: the command is Tier 1 with
// ordinary arguments and Tier 2 only in the form that cannot be undone. This is
// where the policy gets its precision — `git push` is routine, `git push --force`
// overwrites history; `rsync` copies, `rsync --delete` mirrors a deletion.
//
// The list used to include every package manager (install/remove/run), plus
// go/cargo/dotnet run|install|generate and tar extraction on the grounds that
// they execute code or write files. Executing code is not the test;
// irreversibility is. A build or an install can be repeated or undone, so
// those are gone: `npm install`, `npm run build` and `go run ./...` run
// unattended. find -exec IS classified — but on the embedded payload, not the
// find name (see TierFromCommand).
var commandArgRisks map[string]func(args []string) bool

func init() {
	commandArgRisks = map[string]func(args []string) bool{
		// sed -i rewrites the file in place; without a backup suffix the original
		// content is gone. Plain sed only writes to stdout.
		"sed": hasAnyShortFlagPrefix("-i", "--in-place"),
		// rsync --delete makes the destination mirror the source, deleting whatever
		// the source no longer has.
		"rsync": hasAnyArg("--delete", "--delete-after", "--delete-before", "--delete-during", "--del"),
		// git: only the forms that destroy work no reflog or remote still holds.
		"git": func(args []string) bool { return gitArgsIrreversible(args) },
		// curl/wget: a fetch to stdout is Tier 1 (a pipe into a shell is gated by
		// the opacity patterns); a download saved to a path is Tier 2, because the
		// bytes are opaque to this classifier and the next step is usually to run
		// them. See downloadWritesFile for the flag forms.
		"curl": downloadWritesFile,
		"wget": downloadWritesFile,

		// The next group is the "recoverable verb, unrecoverable form" set the
		// policy comment warns about. cp/chmod/chown/mv/ln/tee/kill are routine and
		// stay Tier 1 for ordinary arguments — a node that must ask before it can
		// copy a file is useless. What is NOT routine is aiming them at the paths
		// the operating system itself needs, or at init: overwriting /etc/passwd,
		// chmod -R 000 /, or kill -9 1 leaves a machine no later command can fix,
		// which is exactly the Tier 2 test. Each scanner below is written to fire on
		// that form and only that form.
		"cp":      writesSystemPath,
		"mv":      moveTouchesSystemPath,
		"install": installEscalates,
		"ln":      linkOverwritesSystemPath,
		"tee":     writesSystemPath,
		"chmod":   chmodEscalates,
		"chown":   recursiveOnSystemPath,
		"chgrp":   recursiveOnSystemPath,
		"kill":    killsInitOrEverything,
		"killall": killsInitOrEverything,
		"pkill":   killsInitOrEverything,

		// ssh's payload is a remote command line the positional scan never
		// reaches, plus -o ProxyCommand which executes LOCALLY. Both get the
		// code-level scan.
		"ssh": sshArgsIrreversible,
		// find: -delete removes with no copy; -exec/-execdir/-ok/-okdir embed a
		// whole command — extracted and classified by findExecPayloads at the top
		// of TierFromCommand; the residual risk here stays -delete.
		"find": hasAnyArg("-delete"),
		// crontab: -r wipes the table with no copy; -e execs $EDITOR through a
		// shell (an injected EDITOR is arbitrary code); a positional operand
		// replaces the installed table outright.
		"crontab": crontabArgsIrreversible,
		// Container CLIs: containers, images and volumes carry state no later
		// command recreates — rm/rmi and the prune family are the irreversible
		// forms. docker/podman/nerdctl share the subcommand shape.
		"docker":    dockerArgsIrreversible,
		"podman":    dockerArgsIrreversible,
		"nerdctl":   dockerArgsIrreversible,
		"kubectl":   kubectlArgsIrreversible,
		"oc":        kubectlArgsIrreversible,
		"helm":      helmArgsIrreversible,
		"terraform": terraformArgsIrreversible,
		"tofu":      terraformArgsIrreversible,
		"pulumi":    pulumiArgsIrreversible,
		// vagrant destroy deletes the VM and its disk image.
		"vagrant": subcommandIn("destroy"),
		// Filesystem/volume managers: destroying a zfs dataset, a zpool, a btrfs
		// subvolume or an encrypted volume's header is disk-level data loss.
		"zfs":        subcommandIn("destroy"),
		"zpool":      subcommandIn("destroy", "labelclear"),
		"btrfs":      btrfsArgsIrreversible,
		"nvme":       subcommandIn("format", "sanitize"),
		"cryptsetup": subcommandIn("luksFormat", "erase", "reencrypt"),
		// launchctl bootout ends whole sessions/domains; reboot/shutdown are the
		// launchd spellings of the same power verbs.
		"launchctl": subcommandIn("bootout", "reboot", "shutdown"),
		// pmset sleepnow drops the machine's availability; scheduled power-downs
		// hide the same inside a second positional.
		"pmset": pmsetArgsIrreversible,
		// machinectl shell/login cross the container boundary into another
		// context's privileges.
		"machinectl": subcommandIn("shell"),
		// Network plumbing: deleting or flushing links/addresses/routes/namespaces
		// is an availability loss — the node stops answering its own peers.
		"ip":        ipArgsIrreversible,
		"ifconfig":  ifconfigArgsIrreversible,
		"iptables":  hasAnyArg("-F", "-X", "--flush"),
		"ip6tables": hasAnyArg("-F", "-X", "--flush"),
		"nft":       subcommandIn("flush"),
		"pfctl":     hasAnyArg("-F", "-a"),
		// Database clients whose destructive statement arrives as positionals or
		// an opaque input file rather than a -c/-e flag.
		"sqlite3":   sqliteArgsIrreversible,
		"sqlite":    sqliteArgsIrreversible,
		"redis-cli": redisArgsIrreversible,
		// tmux send-keys / screen -X stuff inject keystrokes into a live terminal
		// — command execution inside a context this classifier cannot see at all.
		"tmux":   tmuxArgsIrreversible,
		"screen": screenArgsIrreversible,
	}
}

// gitArgsIrreversible reports whether a git invocation is one of the forms that
// loses work permanently. Everything else about git — commit, merge, rebase,
// clone, fetch, switching branches — is either recoverable from the reflog or
// not a mutation at all, and gating it made an agent ask permission to do version
// control.
func gitArgsIrreversible(args []string) bool {
	if gitConfigExecIrreversible(args) {
		return true
	}
	pos := gitPositionals(args)
	if len(pos) == 0 {
		return false
	}
	sub := pos[0]
	force := hasShortFlag(args, "f") || hasAnyArg("--force")(args)
	switch sub {
	case "push":
		// A force push (including --force-with-lease[=...] / +refspec) or
		// remote ref deletion overwrites history other machines hold.
		if force || hasAnyArg("--force-with-lease", "--force-if-includes", "--delete", "--mirror", "--prune")(args) || hasShortFlag(args, "d") {
			return true
		}
		for _, a := range args {
			if strings.HasPrefix(a, "--force-with-lease=") || strings.HasPrefix(a, "--force-if-includes=") {
				return true
			}
		}
		for _, p := range pos[1:] {
			if strings.HasPrefix(p, "+") || strings.HasPrefix(p, ":") {
				return true
			}
		}
		return false
	case "reset":
		// --hard discards uncommitted work in the tree; nothing holds a copy.
		return hasAnyArg("--hard")(args)
	case "clean":
		// -f/-x (including any short-flag cluster like -df, -fdx, -xdf)
		// removes untracked files, which by definition are in no commit.
		return hasShortFlag(args, "f") || hasShortFlag(args, "x") || hasAnyArg("--force")(args)
	case "checkout":
		// Path forms ("git checkout -- .") throw away uncommitted edits.
		// Switching branches does not, and is the common case.
		return force || hasAnyArg("--", ".")(args)
	case "restore":
		// `git restore <path>` discards working-tree changes unless it only
		// touches the index (--staged without --worktree).
		if force || hasAnyArg("--", ".")(args) {
			return true
		}
		staged := hasShortFlag(args, "S") || hasAnyArg("--staged")(args)
		worktree := hasShortFlag(args, "W") || hasAnyArg("--worktree")(args)
		return len(pos) > 1 && (!staged || worktree)
	case "branch":
		// -D or -d/-f deletes a branch; unmerged deletes lose commits.
		return hasShortFlag(args, "D") || (force && (hasShortFlag(args, "d") || hasAnyArg("--delete")(args)))
	case "stash":
		return len(pos) > 1 && (pos[1] == "drop" || pos[1] == "clear")
	case "filter-branch":
		// Rewrites every commit in place.
		return true
	case "update-ref":
		// -d deletes a ref outright — a branch deleted this way leaves no
		// reflog entry on the branch itself.
		return hasShortFlag(args, "d") || hasAnyArg("--delete")(args)
	case "tag":
		// -d removes the tag object; an annotated/signed tag's bytes are gone.
		return hasShortFlag(args, "d") || hasAnyArg("--delete")(args)
	case "reflog":
		// expire prunes the recovery net that makes every other operation
		// above recoverable — that is precisely what makes it irreversible.
		return len(pos) > 1 && pos[1] == "expire"
	case "gc":
		// A bare --prune or --prune=now discards every unreachable object;
		// --prune=<date> keeps the safety window and stays routine.
		for _, a := range args {
			if a == "--prune" || a == "--prune=now" || a == "--prune=all" {
				return true
			}
		}
		return false
	case "worktree":
		// worktree remove refuses a dirty tree unless --force, at which point
		// it destroys uncommitted work like checkout -- does.
		return len(pos) > 1 && pos[1] == "remove" && force
	}
	return false
}

// gitConfigExecIrreversible inspects git -c / --config-env overrides before
// the subcommand for keys that execute arbitrary commands (alias.*, sshCommand,
// fsmonitor, hooksPath, pager, editor, diff.external, credential.helper).
func gitConfigExecIrreversible(args []string) bool {
	execKeys := map[string]bool{
		"core.sshcommand":   true,
		"core.fsmonitor":    true,
		"core.hookspath":    true,
		"core.pager":        true,
		"core.editor":       true,
		"diff.external":     true,
		"credential.helper": true,
	}
	check := func(kv string) bool {
		k, v, hasEq := strings.Cut(kv, "=")
		lk := strings.ToLower(strings.TrimSpace(k))
		if strings.HasPrefix(lk, "alias.") && strings.HasPrefix(strings.TrimSpace(v), "!") {
			return true
		}
		if execKeys[lk] {
			return true
		}
		if hasEq && codeEscalates(v) {
			return true
		}
		return false
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		switch {
		case a == "-c":
			if i+1 < len(args) {
				if check(args[i+1]) {
					return true
				}
				i++
			}
		case strings.HasPrefix(a, "-c") && len(a) > 2:
			if check(a[2:]) {
				return true
			}
		case a == "--config-env":
			if i+1 < len(args) {
				if check(args[i+1]) {
					return true
				}
				i++
			}
		case strings.HasPrefix(a, "--config-env="):
			if check(strings.TrimPrefix(a, "--config-env=")) {
				return true
			}
		case a == "-C" || a == "--git-dir" || a == "--work-tree" || a == "--namespace":
			if i+1 < len(args) {
				i++
			}
		case len(a) > 0 && a[0] != '-':
			return false
		}
	}
	return false
}

// gitPositionals returns git's positional arguments with its global
// value-taking flags (-C, -c, --git-dir, --work-tree, --namespace,
// --config-env) and their values removed. Global flags are only consumed
// before the subcommand; after `--`, all remaining arguments are positionals.
func gitPositionals(args []string) []string {
	valueFlags := map[string]bool{
		"-C": true, "-c": true, "--git-dir": true, "--work-tree": true,
		"--namespace": true, "--config-env": true,
	}
	var out []string
	afterDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "" {
			continue
		}
		if !afterDash && a == "--" {
			afterDash = true
			continue
		}
		if !afterDash && a[0] == '-' {
			if len(out) == 0 && valueFlags[a] && i+1 < len(args) {
				i++ // skip the global flag's value
			}
			continue
		}
		out = append(out, a)
	}
	return out
}

// findExecPayloads extracts the argv of every -exec/-execdir/-ok/-okdir
// clause. The payload runs between the flag and its ';' or '+' terminator; an
// unterminated clause consumes the rest of the line, which is how find itself
// would read it.
func findExecPayloads(args []string) [][]string {
	var out [][]string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-exec", "-execdir", "-ok", "-okdir":
		default:
			continue
		}
		start := i + 1
		j := start
		for j < len(args) && args[j] != ";" && args[j] != `\;` && args[j] != "+" {
			j++
		}
		if j > start {
			out = append(out, args[start:j])
		}
		i = j
	}
	return out
}

// sshValueFlags are ssh's option spellings that consume the next argument —
// everything a scanner must skip before the host positional.
var sshValueFlags = map[string]bool{
	"-b": true, "-c": true, "-D": true, "-E": true, "-e": true, "-F": true,
	"-I": true, "-i": true, "-J": true, "-L": true, "-l": true, "-m": true,
	"-O": true, "-o": true, "-p": true, "-Q": true, "-R": true, "-S": true,
	"-W": true, "-w": true,
}

func sshArgsIrreversible(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		var opt string
		switch {
		case a == "-o" && i+1 < len(args):
			opt = args[i+1]
		case strings.HasPrefix(a, "-o") && len(a) > 2:
			opt = a[2:]
		}
		// -o ProxyCommand=… runs a LOCAL shell command to reach the host.
		if k, v, ok := strings.Cut(opt, "="); ok && strings.EqualFold(k, "proxycommand") && codeEscalates(v) {
			return true
		}
	}
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "" || a == "--" {
			continue
		}
		if a[0] == '-' {
			if sshValueFlags[a] && i+1 < len(args) {
				i++
			}
			continue
		}
		pos = append(pos, a)
	}
	// Everything after the host operand is a remote command line — damage on
	// the remote machine counts the same as damage on this one.
	return len(pos) > 1 && codeEscalates(strings.Join(pos[1:], " "))
}

func crontabArgsIrreversible(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "" {
			continue
		}
		if a[0] == '-' && a != "-" {
			// -u/--user selects whose table the operation reads — its value is
			// an operand of the flag, not a table file.
			if a == "-u" || a == "--user" {
				i++
				continue
			}
			// -r removes the whole table; -e opens it in $EDITOR, which is
			// arbitrary code selected by the environment.
			if strings.ContainsAny(a[1:], "re") {
				return true
			}
			continue
		}
		// Any positional (a file, or "-" for stdin) installs a fresh table.
		return true
	}
	return false
}

func dockerArgsIrreversible(args []string) bool {
	pos := positionalArgs("docker", args)
	if len(pos) == 0 {
		return false
	}
	switch pos[0] {
	case "rm", "rmi", "prune":
		return true
	case "system", "container", "image", "volume":
		return len(pos) > 1 && (pos[1] == "rm" || pos[1] == "prune")
	case "compose":
		// `compose rm` drops the project containers; `compose down -v` also
		// drops the named volumes that hold the project's data.
		return len(pos) > 1 && (pos[1] == "rm" ||
			(pos[1] == "down" && hasAnyArg("-v", "--volumes")(args)))
	}
	return false
}

func helmArgsIrreversible(args []string) bool {
	pos := positionalArgs("helm", args)
	return len(pos) > 0 && (pos[0] == "uninstall" || pos[0] == "delete")
}

func kubectlArgsIrreversible(args []string) bool {
	pos := positionalArgs("kubectl", args)
	if len(pos) == 0 {
		return false
	}
	switch pos[0] {
	case "delete":
		// Objects — and with a PVC the data behind it — come straight back only
		// from something outside kubectl.
		return true
	case "replace":
		// --force is delete-then-recreate under a benign verb.
		return hasAnyArg("--force")(args)
	}
	return false
}

func terraformArgsIrreversible(args []string) bool {
	pos := positionalArgs("terraform", args)
	if len(pos) == 0 {
		return false
	}
	// `destroy` is the verb; `apply -destroy` reaches the same plan behind a
	// reversible-looking word.
	return pos[0] == "destroy" || (pos[0] == "apply" && hasAnyArg("-destroy")(args))
}

func pulumiArgsIrreversible(args []string) bool {
	pos := positionalArgs("pulumi", args)
	if len(pos) == 0 {
		return false
	}
	return pos[0] == "destroy" || (pos[0] == "stack" && len(pos) > 1 && pos[1] == "rm")
}

func btrfsArgsIrreversible(args []string) bool {
	pos := positionalArgs("btrfs", args)
	return len(pos) > 1 && pos[0] == "subvolume" && pos[1] == "delete"
}

func pmsetArgsIrreversible(args []string) bool {
	var pos []string
	for _, a := range args {
		if a != "" && a[0] != '-' {
			pos = append(pos, strings.ToLower(a))
		}
	}
	if len(pos) == 0 {
		return false
	}
	if pos[0] == "sleepnow" {
		return true
	}
	// `pmset schedule sleep|shutdown|poweroff` hides the power event behind a
	// scheduling verb; wake/wakeorpoweron keep the machine up.
	if pos[0] == "schedule" || pos[0] == "repeat" {
		for _, p := range pos[1:] {
			if p == "sleep" || p == "shutdown" || p == "poweroff" || p == "shutdownrestart" {
				return true
			}
		}
	}
	return false
}

// ipNetObjects are the `ip` object classes whose deletion or flush takes the
// node off the network — same availability loss the power verbs gate.
var ipNetObjects = map[string]bool{
	"link": true, "address": true, "addr": true, "route": true, "rule": true,
	"netns": true, "neighbour": true, "neighbor": true, "tunnel": true,
	"xfrm": true, "table": true,
}

func ipArgsIrreversible(args []string) bool {
	pos := positionalArgs("ip", args)
	if len(pos) < 2 {
		return false
	}
	obj, verb := pos[0], pos[1]
	if ipNetObjects[obj] {
		switch verb {
		case "delete", "del", "flush", "replace":
			return true
		case "set":
			// `ip link set <dev> down` removes the interface the mesh runs on.
			return obj == "link" && hasAnyArg("down")(args)
		case "add":
			// A blackhole route silently drops traffic — route deletion by
			// another spelling.
			return obj == "route" && hasAnyArg("blackhole", "prohibit")(args)
		}
	}
	return false
}

func ifconfigArgsIrreversible(args []string) bool {
	var pos []string
	for _, a := range args {
		if a != "" && a[0] != '-' {
			pos = append(pos, strings.ToLower(a))
		}
	}
	return len(pos) > 1 && (pos[1] == "down" || pos[1] == "destroy" || pos[1] == "delete" || pos[1] == "unplumb")
}

// sqlite3ValueFlags are the sqlite3 options whose value is data to skip, not
// a statement. -cmd and -init are handled inside the scanner itself.
var sqlite3ValueFlags = map[string]bool{
	"-separator": true, "-newline": true, "-nullvalue": true, "-vfs": true,
	"-memtrace": true, "-file": true,
}

func sqliteArgsIrreversible(args []string) bool {
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-cmd" && i+1 < len(args) {
			// -cmd runs a SQL statement verbatim.
			if codeEscalates(args[i+1]) {
				return true
			}
			i++
			continue
		}
		// -init loads a file of SQL — same opacity as a script path, but the
		// file contents could be anything, so the form itself is gated.
		if a == "-init" {
			return true
		}
		if a == "" || a == "--" {
			continue
		}
		if a[0] == '-' {
			if sqlite3ValueFlags[a] && i+1 < len(args) {
				i++
			}
			continue
		}
		pos = append(pos, a)
	}
	// pos[0] is the database path; every later positional is a statement.
	return len(pos) > 1 && codeEscalates(strings.Join(pos[1:], " "))
}

// redisCliDestructive are the redis verbs that erase state outright — case-
// insensitive, because redis answers either spelling.
var redisCliDestructive = map[string]bool{
	"flushall": true, "flushdb": true, "del": true, "unlink": true,
	"shutdown": true, "eval": true, "evalsha": true, "eval_ro": true,
	"evalsha_ro": true, "script": true, "debug": true, "migrate": true,
	"swapdb": true, "failover": true, "reset": true,
}

var redisCliValueFlags = map[string]bool{
	"-h": true, "-p": true, "-s": true, "-n": true, "-a": true, "-u": true,
	"-t": true, "-i": true, "-r": true, "-d": true, "-l": true,
	"--user": true, "--pass": true, "--db": true, "--timeout": true,
	"--eval": true, "--evalsha": true,
}

func redisArgsIrreversible(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "" || a == "--" {
			continue
		}
		if a[0] == '-' {
			// --eval loads a Lua script file — opaque code, and the script's
			// content decides the blast radius.
			if a == "--eval" || a == "--evalsha" {
				return true
			}
			if redisCliValueFlags[a] && i+1 < len(args) {
				i++
			}
			continue
		}
		if redisCliDestructive[strings.ToLower(a)] {
			return true
		}
	}
	return false
}

func tmuxArgsIrreversible(args []string) bool {
	pos := positionalArgs("tmux", args)
	// send-keys injects input into a live terminal — execution inside a
	// session this classifier has no visibility into.
	return len(pos) > 0 && (pos[0] == "send-keys" || pos[0] == "send")
}

// screenValueFlags are screen's options that consume the next argument —
// important here because "-S name -X cmd" puts the session name in the slot a
// naive positional scan would read as the command.
var screenValueFlags = map[string]bool{
	"-S": true, "-c": true, "-e": true, "-f": true, "-h": true, "-p": true,
	"-T": true, "-t": true, "-X": true, "-r": true, "-R": true,
}

func screenArgsIrreversible(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		// -X's value is the command pushed into the running session —
		// stuff/exec/eval inject keystrokes or exec inside a context this
		// classifier cannot see.
		if a == "-X" && i+1 < len(args) {
			v := args[i+1]
			if v == "stuff" || v == "exec" || v == "eval" {
				return true
			}
			i++
			continue
		}
		if a == "" || a == "--" {
			continue
		}
		if a[0] == '-' {
			if screenValueFlags[a] && i+1 < len(args) {
				i++
			}
			continue
		}
	}
	return false
}

// hasAnyShortFlagPrefix returns a scanner that is true when an argument is one
// of flags, or is that flag with a value attached ("-i.bak", "--in-place=.bak").
func hasAnyShortFlagPrefix(flags ...string) func(args []string) bool {
	return func(args []string) bool {
		for _, a := range args {
			for _, f := range flags {
				if a == f || strings.HasPrefix(a, f+"=") ||
					(!strings.HasPrefix(f, "--") && strings.HasPrefix(a, f)) {
					return true
				}
			}
		}
		return false
	}
}

// systemPathRoots are the directories the running operating system needs in
// order to stay a working system: its accounts, its binaries, its libraries,
// its boot state and its device nodes. Overwriting something under one of them
// is the Tier 2 case this group of scanners exists for — there is no copy of
// /etc/passwd anywhere for a later command to restore.
//
// The list is deliberately narrower than "anything outside the working
// directory". /usr/local and /opt are where locally-installed software lives
// and where a normal deploy writes, so they are absent: gating them would put
// an approval prompt in front of `install -m 755 build/tool /usr/local/bin/`,
// which is exactly the approval fatigue the policy avoids. /tmp, /var/tmp and
// $HOME are likewise ordinary scratch space.
var systemPathRoots = []string{
	"/etc", "/bin", "/sbin", "/lib", "/lib32", "/lib64",
	"/usr/bin", "/usr/sbin", "/usr/lib", "/usr/lib32", "/usr/lib64",
	"/usr/include", "/boot", "/dev", "/proc", "/sys",
	// macOS: the sealed system volume and the system-wide library domain.
	"/System", "/Library", "/private/etc", "/private/var/db",
	// Windows: the OS directory and the program directories.
	`C:\Windows`, `C:\Program Files`, `C:\Program Files (x86)`,
	`C:\ProgramData`,
}

// isSystemPath reports whether p names a path under (or equal to) one of
// systemPathRoots, or the filesystem root itself. It cleans the path first so
// "/etc/../etc/passwd" and "/etc//passwd" resolve the same, but it does NOT
// resolve symlinks: the decision has to be made from the argv alone, before
// anything is executed, and a path that reaches /etc through a symlink is the
// same loss.
func isSystemPath(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return false
	}
	// A destination written as "dir/" is the directory itself.
	p = filepath.Clean(p)
	if p == "/" || p == `\` {
		return true
	}
	// Check against platform-case-folded roots so APFS/NTFS spellings like
	// /ETC/passwd or c:\windows\system32 cannot bypass Tier-2 checks.
	pl := strings.ToLower(p)
	sep := string(filepath.Separator)
	for _, root := range systemPathRoots {
		root = strings.ToLower(filepath.Clean(root))
		if pl == root || strings.HasPrefix(pl, root+sep) {
			return true
		}
	}
	return false
}

// hasShortFlag reports whether a single-letter flag appears in args, including
// inside a cluster: "-sf" carries both -s and -f, which a plain equality or
// prefix test misses. Long flags are matched exactly, with an optional "=value".
func hasShortFlag(args []string, letter string) bool {
	for _, a := range args {
		if a == "" {
			continue
		}
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "--") {
			if a == "--"+letter {
				return true
			}
			continue
		}
		if a[0] != '-' {
			continue
		}
		if strings.ContainsRune(a[1:], rune(letter[0])) {
			return true
		}
	}
	return false
}

// lastPositional returns the final argument that is not a flag and not the
// value of a value-taking flag — the destination slot for cp/mv/ln/install and
// the target slot for tee.
func lastPositional(args []string) string {
	var last string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "" || a == "--" {
			continue
		}
		if a[0] == '-' && a != "-" {
			continue
		}
		last = a
	}
	return last
}

// allPositional returns every argument that is not a flag.
func allPositional(args []string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if a == "" || a == "--" {
			continue
		}
		if a[0] == '-' && a != "-" {
			continue
		}
		out = append(out, a)
	}
	return out
}

// targetDirectory extracts the destination passed via -t / --target-directory
// (GNU cp, mv, install, ln). Without this, lastPositional mistakes a source
// operand for the destination in `cp -t /etc file`.
func targetDirectory(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		switch {
		case a == "-t" || a == "--target-directory":
			if i+1 < len(args) {
				return args[i+1]
			}
		case strings.HasPrefix(a, "--target-directory="):
			return a[len("--target-directory="):]
		case strings.HasPrefix(a, "-t") && len(a) > 2:
			return a[2:]
		}
	}
	return ""
}

// writesSystemPath is the cp/tee shape: the command only reads its sources, so
// only the destination decides the tier.
func writesSystemPath(args []string) bool {
	if td := targetDirectory(args); td != "" {
		return isSystemPath(td)
	}
	dest := lastPositional(args)
	return !isDiscardPath(dest) && isSystemPath(dest)
}

// moveTouchesSystemPath is the mv shape. mv differs from cp in that it removes
// the source, so moving a system file away is as destructive as writing over
// one: `mv /etc/passwd /tmp/x` leaves the machine without an account database
// just as surely as `mv x /etc/passwd` leaves it with a wrong one.
func moveTouchesSystemPath(args []string) bool {
	if td := targetDirectory(args); td != "" && isSystemPath(td) {
		return true
	}
	for _, a := range allPositional(args) {
		if isSystemPath(a) {
			return true
		}
	}
	return false
}

// recursiveOnSystemPath is the chown/chgrp shape: ownership changes are
// recoverable one file at a time, but -R against / or /etc rewrites the system
// in place, and a machine whose files are all owned by the wrong user does not
// boot. Non-recursive chown of a single file stays Tier 1.
func recursiveOnSystemPath(args []string) bool {
	if !hasShortFlag(args, "R") && !hasAnyArg("--recursive")(args) {
		return false
	}
	for _, a := range allPositional(args) {
		if isSystemPath(a) {
			return true
		}
	}
	return false
}

// chmodEscalates catches the two chmod forms that are a blank cheque.
//
//   - A mode that sets setuid or setgid turns an ordinary binary into one that
//     runs as its owner, which is privilege escalation however it is spelled
//     ("u+s", "4755", "2755"). This fires with or without -R because the
//     escalation is in the mode, not the recursion.
//   - A recursive chmod against a system path rewrites the permissions of the
//     whole machine, which is the same unrecoverable state -R chown produces.
//
// `chmod -R 777 .` stays Tier 1: the target is the working directory, and
// re-running the chmod with a sane mode fixes it.
func chmodEscalates(args []string) bool {
	for _, a := range args {
		if a == "" || a[0] == '-' {
			continue
		}
		if modeSetsPrivilegeBits(a) {
			return true
		}
	}
	return recursiveOnSystemPath(args)
}

var (
	chmodClauseRe    = regexp.MustCompile(`^[ugoa]*([+-=][rwxXstugo]+)+$`)
	chmodPrivGrantRe = regexp.MustCompile(`[+=][rwxXstugo]*s`)
)

// modeSetsPrivilegeBits reports whether a chmod mode argument sets setuid,
// setgid or sticky. Handles both spellings: octal ("4755", "04755", "2755")
// and symbolic ("u+s", "u+xs", "g+s", "+s", "a=rwxs", "u+x,g+xs").
func modeSetsPrivilegeBits(mode string) bool {
	if mode == "" {
		return false
	}
	if v, err := strconv.ParseUint(mode, 8, 32); err == nil {
		// Only digits: 04000 setuid, 02000 setgid, 01000 sticky.
		return v&0o7000 != 0
	}
	for _, clause := range strings.Split(mode, ",") {
		if chmodClauseRe.MatchString(clause) && chmodPrivGrantRe.MatchString(clause) {
			return true
		}
	}
	return false
}

// installEscalates catches `install` creating a setuid/setgid binary — the
// classic local root: `install -m 4755 ./pwn /usr/local/bin/pwn` drops a
// setuid-root executable into a PATH directory. An ordinary deploy
// (`install -m 755 tool /usr/local/bin/tool`) stays Tier 1, and a copy onto a
// system path is caught by the same destination test cp uses.
func installEscalates(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-m" || a == "--mode":
			if i+1 < len(args) && modeSetsPrivilegeBits(args[i+1]) {
				return true
			}
		case strings.HasPrefix(a, "--mode="):
			if modeSetsPrivilegeBits(a[len("--mode="):]) {
				return true
			}
		case strings.HasPrefix(a, "-m") && len(a) > 2:
			// Attached spelling: -m4755
			if modeSetsPrivilegeBits(a[2:]) {
				return true
			}
		}
	}
	return writesSystemPath(args)
}

// linkOverwritesSystemPath catches `ln -sf /dev/null /etc/passwd` and its
// siblings: a forced symlink onto a system path replaces the target with a
// pointer to whatever the attacker chose. Without -f ln refuses to clobber an
// existing file, so the plain form is left alone.
func linkOverwritesSystemPath(args []string) bool {
	if !hasShortFlag(args, "f") && !hasAnyArg("--force")(args) {
		return false
	}
	if td := targetDirectory(args); td != "" {
		return isSystemPath(td)
	}
	return isSystemPath(lastPositional(args))
}

// killTargetsAreFatal lists the process names whose death takes the machine
// with it — init and its per-platform aliases.
var killTargetsAreFatal = map[string]bool{
	"1": true, "init": true, "systemd": true, "launchd": true,
}

// killAllSpellings are the patterns that match every process on the box.
var killAllSpellings = map[string]bool{
	"": true, ".": true, "*": true, ".*": true, "^.*": true, "^.*$": true,
	".*$": true, "^.": true, "-1": true,
}

// killsInitOrEverything catches the kill family's unrecoverable forms: killing
// init (or the platform's equivalent) stops the machine, and a match-everything
// pattern does the same in one line. `kill 1234` and `pkill node` are ordinary
// supervision and stay Tier 1 — a killed worker can be restarted, which is why
// the whole family is not gated.
func killsInitOrEverything(args []string) bool {
	for _, a := range args {
		if a == "" {
			continue
		}
		lower := strings.ToLower(strings.TrimSpace(a))
		if killTargetsAreFatal[lower] {
			return true
		}
		// "-1" is the all-processes spelling but reads as a flag; check it
		// before the flag filter below.
		if a == "-1" {
			return true
		}
		if a[0] == '-' {
			continue
		}
		if killAllSpellings[lower] {
			return true
		}
	}
	return false
}

// subcommandIn returns a scanner that is true when the first positional
// argument is one of subs.
func subcommandIn(subs ...string) func(args []string) bool {
	set := make(map[string]bool, len(subs))
	for _, s := range subs {
		set[s] = true
	}
	return func(args []string) bool { return set[firstPositional(args)] }
}

// hasAnyArg reports a scanner that is true when any argument equals one of the
// given flags exactly.
func hasAnyArg(flags ...string) func(args []string) bool {
	return func(args []string) bool {
		for _, a := range args {
			for _, f := range flags {
				if a == f {
					return true
				}
			}
		}
		return false
	}
}

var interpreterValueFlags = map[string][]string{
	"awk":  {"-v", "-F", "--field-separator", "--assign", "-f", "--file", "-i", "--include", "-l", "--load", "-E", "--exec"},
	"gawk": {"-v", "-F", "--field-separator", "--assign", "-f", "--file", "-i", "--include", "-l", "--load", "-E", "--exec"},
	"mawk": {"-v", "-F", "--field-separator", "--assign", "-f", "--file", "-i", "--include", "-l", "--load", "-E", "--exec"},
}

// firstPositionalFor returns the first non-flag argument, skipping the values
// of command-specific option flags (e.g. awk's -v and -F).
func firstPositionalFor(command string, args []string) string {
	extra := interpreterValueFlags[command]
	gitFlags := map[string]bool{
		"-C": true, "-c": true, "--git-dir": true, "--work-tree": true,
		"--namespace": true, "--config-env": true,
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "" {
			continue
		}
		if a[0] == '-' {
			if (gitFlags[a] || takesValue(a, extra)) && i+1 < len(args) {
				i++ // skip the flag's value
			}
			continue
		}
		return a
	}
	return ""
}

// firstPositional returns the first argument that is not a flag (and not a
// value of git's global value-flags like -C/-c), which for git is the
// subcommand.
func firstPositional(args []string) string {
	return firstPositionalFor("", args)
}

// unwrapEnvSplitString handles `env -S "cmd args..."`, attached `-S"..."`,
// clustered `-iS "..."`, and `--split-string=...`: the flag's value is split
// with quote awareness, trailing argv is preserved, and leading env flags /
// KEY=VALUE assignments are unwrapped to return the real command.
func unwrapEnvSplitString(args []string) (string, []string, bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return "", nil, false
		}
		if a == "-u" || a == "--unset" || a == "-C" || a == "--chdir" {
			i++
			continue
		}
		if strings.Contains(a, "=") && !strings.HasPrefix(a, "-") {
			continue
		}
		if a == "" || a[0] != '-' {
			return "", nil, false
		}
		var v string
		nextIdx := i + 1
		switch {
		case a == "-S" || a == "--split-string":
			if i+1 >= len(args) {
				return "", nil, false
			}
			v = args[i+1]
			nextIdx = i + 2
		case strings.HasPrefix(a, "--split-string="):
			v = strings.TrimPrefix(a, "--split-string=")
		case len(a) > 2 && a[1] != '-' && strings.ContainsRune(a[1:], 'S'):
			idx := strings.IndexByte(a[1:], 'S')
			tail := a[1+idx+1:]
			if tail != "" {
				v = tail
			} else {
				if i+1 >= len(args) {
					return "", nil, false
				}
				v = args[i+1]
				nextIdx = i + 2
			}
		default:
			continue
		}
		fields := splitQuotedArgs(v)
		if len(fields) == 0 {
			return "", nil, false
		}
		if nextIdx < len(args) {
			fields = append(fields, args[nextIdx:]...)
		}
		if inner, innerArgs, ok := unwrapEnvSplitString(fields); ok {
			return inner, innerArgs, true
		}
		if inner, innerArgs := unwrapPassThrough("env", fields); inner != "" {
			return inner, innerArgs, true
		}
		return fields[0], fields[1:], true
	}
	return "", nil, false
}

// splitQuotedArgs splits a command line (for env -S) respecting single quotes,
// double quotes, and backslash escapes without breaking on spaces inside quotes.
func splitQuotedArgs(s string) []string {
	var out []string
	var cur strings.Builder
	inTok := false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
				continue
			}
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				continue
			}
			cur.WriteByte(c)
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			inTok = true
			continue
		}
		if c == '\\' && i+1 < len(s) {
			i++
			cur.WriteByte(s[i])
			inTok = true
			continue
		}
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			if inTok {
				out = append(out, cur.String())
				cur.Reset()
				inTok = false
			}
			continue
		}
		cur.WriteByte(c)
		inTok = true
	}
	if inTok {
		out = append(out, cur.String())
	}
	return out
}

// irreversibleCodePatterns are substrings in interpreter code that reach an
// irreversible operation the token scan cannot see. Two kinds:
//
//   - Language-level deletion. `os.remove(...)`, `fs.rmSync(...)` and
//     `Remove-Item` destroy files without any token named "rm" appearing.
//   - Opacity. Decoded, encoded or piped-into-a-shell code is not readable here
//     at all, so it is graded by what it could be rather than by what it says.
//     This is the one place the classifier still fails closed, and it is narrow
//     on purpose: an ordinary pipeline is fine, a base64 blob fed to a shell is
//     not.
//
// Composition itself is deliberately absent. `$(`, `|`, `;`, `&&`, `>` used to
// escalate on sight, which made `bash -c "ls | wc -l"` a Tier 2 operation
// requiring human approval. The token scan reads every stage of a pipeline and
// both sides of a `&&`, so it no longer needs the blunt instrument.
var irreversibleCodePatterns = []string{
	// Deletion through a language runtime rather than a command.
	"os.remove", "os.unlink", "os.rmdir", "os.removedirs", "shutil.rmtree",
	"removeall", "rmsync", "unlinksync", "rmdirsync", "unlink(",
	"remove-item", "fileutils.rm", "file.delete", "clear-disk", "format-volume",
	// Opacity: code that is decoded, or handed to a shell, at run time.
	"base64 -d", "base64 --decode", "-encodedcommand", "frombase64string",
	"eval ", "eval(", "| sh", "|sh", "| bash", "|bash", "| zsh", "|zsh",
	"| sudo", "|sudo", "iex ", "invoke-expression",
	// Database destruction reached through a client shell's -c/-e/--eval flag,
	// or written verbatim inside an opaque command line. Matching the
	// statement shape (not the client name) keeps `bash -c 'psql -c "drop
	// table t"'` and `sqlite3 db 'drop table t'` on the same footing.
	"drop table", "drop database", "drop schema", "truncate table",
	"delete from", "drop index", "drop view", "drop trigger", "drop role",
	"drop user", "drop collection", "dropdatabase", "dropcollection",
	"flushall", "flushdb",
}

// passThroughVerbs are commands that execute a later argument as the real
// command rather than doing the work themselves. First-word matching on these
// would classify the wrapper (benign) instead of the payload (possibly
// destructive), so the real command is located and classified instead.
var passThroughVerbs = map[string]bool{
	"env": true, "nohup": true, "timeout": true, "nice": true,
	"busybox": true, "xargs": true, "command": true, "stdbuf": true,
	// Same shape (wrapper [flags] cmd args…): detaching, unbuffering and
	// re-prioritising a command all leave the payload as the first positional.
	"setsid": true, "unbuffer": true, "ionice": true, "eatmydata": true,
	"proxychains": true, "proxychains4": true,
}

// passThroughValueFlags lists, per pass-through wrapper, the flags that take a
// separate argument. That argument belongs to the flag, not the wrapper, so it
// must be skipped rather than classified as the real command — "timeout -s KILL
// 5 rm" runs rm, not KILL.
var passThroughValueFlags = map[string][]string{
	"timeout": {"-s", "--signal", "-k", "--kill-after"},
	"xargs":   {"-I", "--replace", "-E", "--eof", "-n", "--max-args", "-P", "--max-procs", "-L", "--max-lines", "-a", "--arg-file"},
	"nice":    {"-n", "--adjustment"},
	"env":     {"-u", "--unset", "-C", "--chdir", "-S", "--split-string"},
	"stdbuf":  {"-i", "--input", "-o", "--output", "-e", "--error"},
	"ionice":  {"-c", "--class", "-n", "--classdata", "-p", "--pid"},
}

// unwrapPassThrough returns the first argument that names a command (not a
// flag, a flag's value, a KEY=VALUE assignment, or a bare number) together with
// the arguments that follow it, so the caller can classify the real command. It
// returns ("", nil) when args contains no command.
func unwrapPassThrough(command string, args []string) (string, []string) {
	valueFlags := passThroughValueFlags[command]
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "" {
			continue
		}
		if a[0] == '-' {
			if takesValue(a, valueFlags) && i+1 < len(args) {
				i++ // skip the flag's value argument
			}
			continue
		}
		if strings.Contains(a, "=") || isNumeric(a) || (command == "timeout" && isDuration(a)) {
			continue
		}
		return a, args[i+1:]
	}
	return "", nil
}

// isDuration reports whether s is a timeout duration literal such as "5",
// "5s", "1.5m", "2h", or "1d".
func isDuration(s string) bool {
	if s == "" {
		return false
	}
	switch s[len(s)-1] {
	case 's', 'S', 'm', 'M', 'h', 'H', 'd', 'D':
		s = s[:len(s)-1]
	}
	if s == "" {
		return false
	}
	digits, dots := 0, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
		} else if c == '.' && dots == 0 {
			dots++
		} else {
			return false
		}
	}
	return digits > 0
}

// takesValue reports whether a is one of the wrapper's value-taking flags.
func takesValue(a string, valueFlags []string) bool {
	for _, f := range valueFlags {
		if a == f {
			return true
		}
	}
	return false
}

// isNumeric reports whether s is a run of ASCII digits (a bare duration like
// "5" that timeout/nice take before the real command).
func isNumeric(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// normalizeCommand reduces a command to its bare executable name: strips a
// directory path and a Windows ".exe" suffix, so "/bin/rm" and "rm.exe" match
// the same verb tables as "rm".
func normalizeCommand(command string) string {
	if i := strings.LastIndexAny(command, `/\`); i >= 0 {
		command = command[i+1:]
	}
	if len(command) > 4 && strings.EqualFold(command[len(command)-4:], ".exe") {
		command = command[:len(command)-4]
	}
	return strings.ToLower(command)
}

// codeArgs returns every code snippet an interpreter was asked to run across
// all accepted flags and occurrences. Collecting all hits prevents an earlier
// flag whose value contains the code letter (e.g. `python3 -Xpycache_prefix=…
// -c "os.remove('x')"`) or a decoy `-e '1'` from masking the destructive one.
func codeArgs(flags []string, args []string) []string {
	var out []string
	for _, flag := range flags {
		if len(flag) < 2 {
			continue
		}
		out = append(out, codeArgsFor(flag, args)...)
	}
	return out
}

// codeArgsFor collects every value supplied to flag across separated
// ("-c CODE"), attached ("-cCODE"), clustered ("-uc CODE"), and long-option
// ("--eval=CODE" / "/c:CODE") spellings.
func codeArgsFor(flag string, args []string) []string {
	long := strings.HasPrefix(flag, "--") || (flag[0] == '/' && len(flag) > 2)
	fold := flag[0] == '/' || long || (flag[0] == '-' && len(flag) > 2)
	eqFlag := func(a string) bool {
		if fold {
			return strings.EqualFold(a, flag)
		}
		return a == flag
	}
	target := rune(flag[1])
	if fold && target >= 'A' && target <= 'Z' {
		target += 'a' - 'A'
	}
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if eqFlag(a) {
			if i+1 < len(args) {
				if args[i+1] == "--" && i+2 < len(args) {
					out = append(out, args[i+2])
					i += 2
				} else {
					out = append(out, args[i+1])
					i++
				}
			}
			continue
		}
		if len(a) <= len(flag) {
			continue
		}
		if eqFlag(a[:len(flag)]) && (a[len(flag)] == '=' || a[len(flag)] == ':') {
			out = append(out, a[len(flag)+1:])
			continue
		}
		if long || len(flag) > 2 {
			continue
		}
		if a[0] != flag[0] || a[1] == '-' {
			continue
		}
		if rest, ok := attachedShortValue(a, target, fold); ok {
			if rest != "" {
				out = append(out, rest)
			} else if i+1 < len(args) {
				if args[i+1] == "--" && i+2 < len(args) {
					out = append(out, args[i+2])
					i += 2
				} else {
					out = append(out, args[i+1])
					i++
				}
			}
		}
	}
	return out
}

// attachedShortValue splits a short-flag argument at the code flag's letter and
// returns whatever follows it. It stops scanning at '=', ':', '/', or '\' so
// paths and option values don't masquerade as short-flag clusters.
func attachedShortValue(arg string, letter rune, fold bool) (string, bool) {
	for i, r := range arg[1:] {
		if r == '=' || r == ':' || r == '/' || r == '\\' {
			break
		}
		cr := r
		if fold && cr >= 'A' && cr <= 'Z' {
			cr += 'a' - 'A'
		}
		if cr == letter {
			return arg[1+i+len(string(r)):], true
		}
	}
	return "", false
}

// destructiveCodeTokens are language-level deletion primitives. They are not
// commands, so they never appear in irreversibleVerbs, but they destroy data
// exactly like `rm` does — `perl -e 'unlink "/etc/passwd"'` is the same loss as
// `rm /etc/passwd` and used to grade Tier 1 because the token "unlink" matched
// nothing. The multi-character spellings are matched as whole tokens by
// codeTokens, which splits on quotes, parens and dots-as-separators via the
// punctuation list; the dotted forms are covered by irreversibleCodePatterns.
var destructiveCodeTokens = map[string]bool{
	"unlink": true, "unlinkat": true, "rmtree": true, "remove_tree": true,
	"rm_rf": true, "removetree": true, "rmtree_sync": true,
}

// codeEscalates reports whether interpreter code reaches an irreversible
// operation. It is the classifier for anything that runs code rather than doing
// work itself: `bash -c`, `python -c`, `cmd /c`, an opaque wrapper's joined argv.
//
// The question it answers changed with the policy. It used to end in
// `return !isPureOutput(lower)` — anything that was not literally an `echo` was
// Tier 2, so `bash -c "ls"` needed human approval. Now it asks whether the code
// names something that cannot be undone, or hides what it runs.
func codeEscalates(code string) bool {
	lower := strings.ToLower(code)
	for _, tok := range codeTokens(lower) {
		if irreversibleVerbs[tok] || destructiveCodeTokens[tok] {
			return true
		}
		// The top-level command is normalized to its basename before lookup,
		// but code inside `bash -c` was compared token-for-token: "/bin/rm"
		// and "/usr/bin/sudo" matched nothing and the whole call graded
		// Tier 1. Normalize each token the same way.
		if base := normalizeCommand(tok); base != tok {
			if irreversibleVerbs[base] || destructiveCodeTokens[base] {
				return true
			}
		}
	}
	for _, pat := range irreversibleCodePatterns {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	// A download saved to a path inside the code is the two-step form of
	// `curl … | sh`: the fetch is Tier 1 on its own, so the write is what the
	// classifier has to see.
	if codeDownloads(lower) {
		return true
	}
	// The same two-step form in the spellings the flag-shaped scan above
	// cannot see: a redirect or a pipeline sink writes the fetched bytes to a
	// path, and process substitution runs them without ever naming one.
	if processSubstitutionFetch(lower) {
		return true
	}
	if fetchWriteCombo(lower) {
		return true
	}
	// Run commandArgRisks against each statement in the shell snippet (with
	// original casing preserved for flags like git branch -D / chown -R) so
	// `bash -c "git push --force"` or `bash -c "git clean -df"` cannot bypass
	// the top-level scanners.
	for _, toks := range splitShellStatements(code) {
		cmd, cmdArgs := toks[0], toks[1:]
		for depth := 0; depth < 8 && len(cmd) > 0; depth++ {
			norm := normalizeCommand(cmd)
			if commandPrefixWords[norm] {
				if len(cmdArgs) == 0 {
					break
				}
				cmd, cmdArgs = cmdArgs[0], cmdArgs[1:]
				continue
			}
			if passThroughVerbs[norm] {
				next, nextArgs := unwrapPassThrough(norm, cmdArgs)
				if next == "" {
					break
				}
				cmd, cmdArgs = next, nextArgs
				continue
			}
			if strings.Contains(cmd, "=") {
				if len(cmdArgs) == 0 {
					cmd = ""
					break
				}
				cmd, cmdArgs = cmdArgs[0], cmdArgs[1:]
				continue
			}
			if (norm == "powershell" || norm == "pwsh") && hasEncodedCodeFlag(cmdArgs) {
				return true
			}
			if risk := commandArgRisks[norm]; risk != nil && risk(cmdArgs) {
				return true
			}
			break
		}
	}
	return false
}

// splitShellStatements splits a shell snippet into argv slices per statement
// while preserving quote grouping and original casing for flag scanners.
func splitShellStatements(code string) [][]string {
	var stmts [][]string
	var cur []string
	var tok strings.Builder
	hasTok := false
	quote := byte(0)
	flushTok := func() {
		if hasTok {
			cur = append(cur, tok.String())
			tok.Reset()
			hasTok = false
		}
	}
	flushStmt := func() {
		flushTok()
		if len(cur) > 0 {
			stmts = append(stmts, cur)
			cur = nil
		}
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		if quote != 0 {
			if quote == '"' && c == '\\' && i+1 < len(code) {
				i++
				tok.WriteByte(code[i])
				continue
			}
			if c == quote {
				quote = 0
				continue
			}
			tok.WriteByte(c)
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
			hasTok = true
		case '\\':
			if i+1 < len(code) {
				i++
				tok.WriteByte(code[i])
				hasTok = true
			}
		case ' ', '\t':
			flushTok()
		case ';', '&', '|', '\n', '\r', '(', ')', '`':
			flushStmt()
		default:
			tok.WriteByte(c)
			hasTok = true
		}
	}
	flushStmt()
	return stmts
}

// codeTokens splits code into command-position candidates. It breaks on shell
// metacharacters as well as whitespace, so every stage of a pipeline and both
// sides of a `;` or `&&` are scanned — `ls;rm -rf /` yields "rm", where a plain
// whitespace split yields "ls;rm" and matches nothing. Quotes and parentheses
// are separators too, which is what finds the verb inside `os.execute('rm -rf x')`
// and `do shell script "rm -rf x"`.
func codeTokens(lower string) []string {
	return strings.FieldsFunc(lower, func(r rune) bool {
		switch r {
		case ' ', '\t', '\n', '\r', '|', '&', ';', '(', ')', '`', '<', '>',
			'"', '\'', '{', '}', '[', ']', ',', '=':
			return true
		}
		return false
	})
}
