// SPDX-License-Identifier: AGPL-3.0-or-later

// Pure helpers for the composer's `@file` attachments and `/export`
// transcript serialization — kept apart from the view so node --test can
// hit them without a DOM. The i18n import is safe here: index.ts guards
// every browser API it touches.

import { t } from '../i18n/index.ts'
import { splitReportHead, type ReportHead } from './report-head.ts'

/** The bytes behind an image the console shows: a path, plus the thread that
 *  means it. A workspace path is the thread's own — relative to its worktree —
 *  so /api/fs/image anchors it there and admits that worktree as a readable
 *  root only when the session is named. Without one, "shot.png" resolves
 *  against the node's work path and misses. */
export function imageBytesUrl(path: string, session?: string | null): string {
  const q = `path=${encodeURIComponent(path)}`
  return `/api/fs/image?${q}${session ? `&session=${encodeURIComponent(session)}` : ''}`
}

/** The `@path` token under the caret: [start, caret) covers `@token`, where
 *  token may be a partial path the /api/fs/files endpoint filters on. */
export function atQuery(
  text: string,
  caret: number,
): { start: number; token: string } | null {
  const before = text.slice(0, caret)
  const m = /(^|\s)@([^\s@]*)$/.exec(before)
  if (!m || m[2] === undefined) return null
  return { start: caret - m[2].length - 1, token: m[2] }
}

/** Markdown fence language for an @file attachment — mirrors the TUI's
 *  fenceLang so the model sees code, not prose. */
export function fenceLang(path: string): string {
  const ext = path.slice(path.lastIndexOf('.')).toLowerCase()
  const table: Record<string, string> = {
    '.go': 'go', '.py': 'python', '.ts': 'typescript', '.tsx': 'typescript',
    '.js': 'javascript', '.jsx': 'javascript', '.rs': 'rust',
    '.sh': 'bash', '.bash': 'bash', '.zsh': 'bash',
    '.yaml': 'yaml', '.yml': 'yaml', '.json': 'json', '.md': 'markdown',
    '.sql': 'sql', '.c': 'c', '.h': 'c', '.cpp': 'cpp', '.cc': 'cpp',
    '.hpp': 'cpp', '.java': 'java', '.toml': 'toml',
  }
  return table[ext] ?? ''
}

export interface FsReadResult {
  content?: string
  truncated?: boolean
}

/** Which tray tile a file gets: images preview their own pixels, everything
 *  else gets an icon and its name. The declared type is what a paste and a
 *  drop give us; the extension is the fallback, because a drag out of a file
 *  manager can arrive with an empty type. */
export function isImageFile(file: { type?: string; name?: string }): boolean {
  const type = (file.type ?? '').toLowerCase()
  if (type) return type.startsWith('image/') && type !== 'image/svg+xml'
  // SVG is markup, and /api/fs/image refuses it (a script-bearing document
  // must not come back under the file's own content type). Counting it here
  // gave the pill a magnifier that silently did nothing.
  return /\.(png|jpe?g|gif|webp|bmp|avif)$/.test((file.name ?? '').toLowerCase())
}

/** Extensions whose bytes must never be inlined into a prompt. A ref to one of
 *  these stays a bare path for the agent to open itself: `/api/fs/read` hands
 *  back raw bytes as a string, so a fenced block around a PNG would paste the
 *  image's own binary into the model's context as mojibake.
 *
 *  SVG is deliberately absent: it previews as an image in the tray, but it is
 *  markup underneath, and the source is more use to the agent than a path. */
const BINARY_EXT =
  /\.(png|jpe?g|gif|webp|bmp|avif|ico|icns|tiff?|pdf|zip|gz|tgz|bz2|xz|7z|rar|tar|mp[34]|m4a|wav|ogg|flac|mov|avi|mkv|webm|woff2?|ttf|otf|eot|exe|dll|so|dylib|bin|class|jar|wasm|db|sqlite3?|parquet|onnx|pt|safetensors)$/i

/** True for a path whose content is bytes, not text. */
export function isBinaryRef(path: string): boolean {
  return BINARY_EXT.test(path)
}

/** The files dock hands 插入 a path with an optional `:line` suffix. The
 *  suffix is a UI anchor for the file viewer, not part of the path the prompt
 *  expands — keep it on the pill's label, drop it from the `@path` token. */
export function splitFileRef(raw: string): { path: string; label: string } {
  const m = /^(.*):(\d+)$/.exec(raw)
  const path = m?.[1] || raw
  const line = m?.[2]
  const base = path.split(/[\\/]/).pop() || path
  return { path, label: base + (line ? `:${line}` : '') }
}

/** The name a reader knows an attached file by.
 *
 *  An upload lands on disk as `<unix-millis>-<original name>` so two pastes of
 *  the same name cannot overwrite each other (panel/sessions.go); the stamp is
 *  bookkeeping, not part of the name, and the bubble would otherwise show a
 *  thirteen-digit number in front of every screenshot. */
export function fileLabel(path: string): string {
  const base = path.split(/[\\/]/).pop() || path
  return base.replace(/^\d{13}-/, '')
}

/** Fold the composer tray's uploads into the prompt. Each one rides as an
 *  `@path` token so `expandFileRefs` sees it — text files then arrive as
 *  fenced blocks, and binary ones stay paths for the agent to open. */
export function withAttachments(text: string, mentions: string[]): string {
  const uniq = [...new Set(mentions.filter(Boolean))]
  if (uniq.length === 0) return text
  // Quote paths that the bare-token parser would split or trim.
  const refs = uniq.map((path) => /[\s"]|[.,;:!?)]$/.test(path) ? JSON.stringify(path) : path)
  const block = ['', '', 'Attached files (read them from the workspace):', ...refs.map((ref) => `- @${ref}`)].join('\n')
  const body = text.trim()
  return body ? body + block : block.trimStart()
}

/** Expand every `@path` token via `read` into fenced blocks appended after
 *  the prompt — the same transformation the REPL applies before the prompt
 *  leaves the CLI. Unresolvable tokens (emails, decorators) pass through
 *  untouched, matching TUI behavior, and a path mentioned twice expands
 *  once. Binary refs are listed as attachments but not inlined. */
export async function expandFileRefs(
  text: string,
  read: (path: string) => Promise<FsReadResult>,
  skip?: (token: string) => boolean,
): Promise<{ prompt: string; attached: string[] }> {
  const blocks: string[] = []
  const attached: string[] = []
  const seen = new Set<string>()
  for (const [, token] of text.matchAll(/(?:^|\s)@("(?:[^"\\]|\\.)*"|[^\s"]\S*)/g)) {
    if (!token) continue
    try {
      const raw = token.startsWith('"') ? JSON.parse(token) as string : token.replace(/[.,;:!?)]+$/, '')
      if (!raw || seen.has(raw) || skip?.(raw)) continue
      const f = await read(raw)
      seen.add(raw)
      attached.push(raw)
      if (isBinaryRef(raw)) continue
      const body = (f.content ?? '').replace(/\n+$/, '') + (f.truncated ? '\n… (truncated)' : '')
      blocks.push(`\`${raw}\`:\n\`\`\`${fenceLang(raw)}\n${body}\n\`\`\``)
    } catch {
      // not a readable path — leave the token alone
    }
  }
  if (blocks.length === 0) return { prompt: text, attached }
  return { prompt: `${text}\n\n${blocks.join('\n\n')}`, attached }
}

export interface ExportMsg {
  delivery?: string
  delivery_truncated?: boolean
  role: string
  text: string
  thought?: string
}

/** `/export`: serialize the transcript to Markdown — the web equivalent of
 *  the REPL writing chat-<ts>.md to disk.
 *
 *  A finished task's turn starts with the finalizer's wire prefix —
 *  `[failed] @codex · 标题` — which the thread strips and draws as a chip.
 *  Dumped verbatim into the export it reads as console debris in an otherwise
 *  human document, so the same split applies here: the head becomes a bold
 *  line naming the state, the agent and the job, and only the body is prose. */
export function exportMarkdown(
  msgs: ExportMsg[],
  meta: { project?: string | null; title?: string | null },
): string {
  const lines: string[] = [
    `# OpenPanda conversation`,
    ``,
    `_${new Date().toISOString()}${meta.project ? ` · project ${meta.project}` : ''}_`,
  ]
  for (const m of msgs) {
    const head = m.role === 'user' ? null : splitReportHead(m.text ?? '')
    lines.push('', `## ${m.role === 'user' ? t('sessions.you') : 'Panda'}`, '')
    if (head) {
      lines.push(reportHeadLine(head))
      const body = (m.delivery || head.body).trim()
      if (m.delivery_truncated) lines.push('', t('sessions.deliveryTruncated'))
      if (body) lines.push('', body)
    } else {
      lines.push(m.text.trim())
    }
    if (m.thought) {
      lines.push('', `<details><summary>thought</summary>`, '', m.thought.trim(), `</details>`)
    }
  }
  return lines.join('\n')
}

/** A report head as one Markdown line: the localized state in bold, then who
 *  ran it and what the job was. The `[state]` brackets stay behind — they are
 *  the protocol, not the report. */
function reportHeadLine(head: ReportHead): string {
  const label = t(`state.${head.state}`)
  const rest = [head.agent ? `@${head.agent}` : '', head.title].filter(Boolean)
  return rest.length === 0 ? `**${label}**` : `**${label}** · ${rest.join(' · ')}`
}

/** Filesystem-safe filename for the export download. */
export function exportFilename(title?: string | null): string {
  const name = (title ?? '')
    .replace(/[^\w-]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 48)
  return `${name || 'chat'}.md`
}
