// SPDX-License-Identifier: AGPL-3.0-or-later

import { useState } from 'preact/hooks'
import { workTaskKey, type WorkTask, type WorkTaskSignal } from '../api/client'
import { t, locale } from '../i18n'
import { Icon } from '../components/icons'

export type Member = { accountId: string; name: string; role: string }
export type Directory = Map<string, Member[] | null>
export function spaceKey(connection: string, workspace: string, space: string) {
  return JSON.stringify([connection, workspace, space])
}

function statusLabel(status: string) {
  if (status === 'waiting') return t('work.waiting')
  const mapped = status === 'open' ? 'pending' : status === 'doing' ? 'running' : status
  return t('todos.status.' + mapped, status)
}

function dueLabel(due: WorkTask['snapshot']['dueAt']) {
  if (!due) return t('work.noDue')
  // Calendar dates and wall times have no offset. Format their fields without
  // converting through the browser timezone (including daylight-saving gaps).
  const wall = due.kind !== 'zoned_datetime' || !!due.timezone
  const date = new Date(wall ? due.value.replace(' ', 'T') + (due.kind === 'date' ? 'T00:00:00Z' : 'Z') : due.value)
  if (Number.isNaN(date.getTime())) return due.value
  const fmt = new Intl.DateTimeFormat(locale(), {dateStyle: 'medium', timeStyle: due.kind === 'date' ? undefined : 'short', timeZone: wall ? 'UTC' : undefined})
  return [fmt.format(date), due.timezone].filter(Boolean).join(' ')
}

export function TaskFacts({ task, directory }: { task: WorkTask; directory?: Directory | null }) {
  const s = task.snapshot
  const members = directory?.get(spaceKey(task.connectionId, s.key.workspaceId, s.key.spaceId))
  const owners = (s.assigneeAccountIds || []).map(id => id === task.accountId ? t('work.me') : members?.find(m => m.accountId === id)?.name || t('work.unknownMember'))
  const source = [task.local ? t('workspace.local') : s.spaceName || 'TSync', s.projectName].filter(Boolean).join(' / ')
  return <dl class="board-facts">
    <div><dt><Icon name="folder" size={15} />{t('work.source')}</dt><dd>{source}</dd></div>
    <div><dt><Icon name="activity" size={15} />{t('work.status')}</dt><dd><span class="board-status" data-status={s.status}>{statusLabel(s.status)}</span></dd></div>
    <div><dt><Icon name="user" size={15} />{t('work.owner')}</dt><dd>{task.local ? t('work.me') : owners.join(t('work.nameSeparator')) || t('work.unassigned')}</dd></div>
    <div><dt><Icon name="clock" size={15} />{t('work.due')}</dt><dd>{s.dueAt ? <time dateTime={s.dueAt.value}>{dueLabel(s.dueAt)}</time> : t('work.noDue')}</dd></div>
  </dl>
}

function taskBucket(task: WorkTask, signal?: WorkTaskSignal): 'attention' | 'in_progress' | 'todo' | 'done' {
  if (signal?.bucket === 'attention' || signal?.bucket === 'in_progress' || signal?.bucket === 'todo' || signal?.bucket === 'done') {
    return signal.bucket
  }
  const st = task.snapshot.status
  if (st === 'done' || st === 'cancelled' || st === 'archived') return 'done'
  if (st === 'blocked' || st === 'waiting' || st === 'review') return 'attention'
  if (st === 'doing' || st === 'running') return 'in_progress'
  return 'todo'
}

function signalBadges(signal?: WorkTaskSignal): { label: string; tone: string }[] {
  if (!signal) return []
  const badges: { label: string; tone: string }[] = []
  if (signal.needsDecision) badges.push({ label: t('work.signal.needsDecision'), tone: 'attention' })
  else if (signal.error) badges.push({ label: t('work.signal.failed'), tone: 'attention' })
  if (signal.hasDraft && !signal.needsDecision) badges.push({ label: t('work.signal.hasDraft'), tone: 'progress' })
  else if (signal.runState && ['claiming', 'leased', 'running', 'queued', 'recovering'].includes(signal.runState)) {
    badges.push({ label: t('work.signal.preparing'), tone: 'progress' })
  }
  if (signal.hasResearch) badges.push({ label: t('work.signal.hasResearch'), tone: 'info' })
  if (signal.syncPending) badges.push({ label: t('work.signal.syncPending'), tone: 'warn' })
  return badges
}

function sortTasksByUrgency(list: WorkTask[]): WorkTask[] {
  return [...list].sort((a, b) => {
    const pa = a.snapshot.priority ?? 0
    const pb = b.snapshot.priority ?? 0
    if (pa !== pb) return pb - pa
    const da = a.snapshot.dueAt?.value || '9999-99-99'
    const db = b.snapshot.dueAt?.value || '9999-99-99'
    if (da !== db) return da.localeCompare(db)
    return a.snapshot.title.localeCompare(b.snapshot.title)
  })
}

export function TaskBoard({ tasks, directory, open, ready, signals, bucketFilter = '', onClearBucket, onPrepare, preparingKey = '', onCreate }: {
  tasks: WorkTask[]; directory?: Directory | null; open(task: WorkTask): void; ready: boolean
  signals?: Record<string, WorkTaskSignal>; bucketFilter?: string; onClearBucket?(): void
  onPrepare?(task: WorkTask): void; preparingKey?: string; onCreate?(): void
}) {
  const [query, setQuery] = useState('')
  const [status, setStatus] = useState('')
  const [owner, setOwner] = useState('')
  const needle = query.trim().toLocaleLowerCase()
  const signalFor = (task: WorkTask) => signals?.[task.connectionId + ':' + workTaskKey(task)]
  const visible = tasks.filter(task => {
    const { snapshot: s, accountId, local } = task
    if (status && s.status !== status) return false
    const owners = s.assigneeAccountIds || []
    if (owner === 'me' && !local && !owners.includes(accountId)) return false
    if (owner === 'unassigned' && (local || owners.length)) return false
    if (bucketFilter && taskBucket(task, signalFor(task)) !== bucketFilter) return false
    if (!needle) return true
    return [s.title, s.description, s.projectName, s.spaceName].some(value => value?.toLocaleLowerCase().includes(needle))
  })
  const groups: Record<'attention' | 'in_progress' | 'todo' | 'done', WorkTask[]> = {
    attention: [], in_progress: [], todo: [], done: [],
  }
  for (const task of visible) {
    groups[taskBucket(task, signalFor(task))].push(task)
  }
  const activeCount = groups.attention.length + groups.in_progress.length + groups.todo.length
  const totalActive = tasks.filter(task => taskBucket(task, signalFor(task)) !== 'done').length
  const hasFilters = !!(query || status || owner || bucketFilter)

  const renderCard = (task: WorkTask) => {
    const key = task.connectionId + ':' + workTaskKey(task)
    const sig = signalFor(task)
    const badges = signalBadges(sig)
    const bucket = taskBucket(task, sig)
    const canQuickPrepare = !task.local && bucket !== 'done' && !!onPrepare && !sig?.runState && !sig?.eligibilityReason && !!task.snapshot.permissions.execute
    return <article class="card board-task" key={key}>
      <button class="work-title" onClick={() => open(task)}>
        <span>{task.snapshot.title}</span>
        <Icon name="chevron-right" size={16} />
      </button>
      {badges.length > 0 && <div class="work-signal-row">{badges.map((b, i) => <span key={i} class="work-signal-badge" data-tone={b.tone}>{b.label}</span>)}</div>}
      <TaskFacts task={task} directory={directory} />
      {bucket !== 'done' && (sig?.needsDecision || sig?.hasDraft || canQuickPrepare) && <div class="work-card-actions">
        {sig?.needsDecision && <button type="button" class="btn small primary" onClick={() => open(task)}>{t('work.card.confirmNow')}</button>}
        {!sig?.needsDecision && sig?.hasDraft && <button type="button" class="btn small" onClick={() => open(task)}>{t('work.card.viewDraft')}</button>}
        {canQuickPrepare && <button type="button" class="btn small" disabled={preparingKey === key} onClick={() => onPrepare?.(task)}>{t('work.card.prepareNow')}</button>}
      </div>}
    </article>
  }

  return <section class="task-board">
    <div class="board-head">
      <h2>{t('work.taskList')}</h2>
      {tasks.length > 0 && <span class="space-count">{hasFilters ? `${visible.length} / ${tasks.length}` : `${totalActive} ${t('work.unfinishedShort')}`}</span>}
    </div>
    {tasks.length > 0 && <div class="board-tools"><label class="board-search"><Icon name="search" size={16} /><input type="search" aria-label={t('work.search')} placeholder={t('work.search')} value={query} onInput={e => setQuery(e.currentTarget.value)} /></label>
      <select aria-label={t('work.status')} value={status} onChange={e => setStatus(e.currentTarget.value)}><option value="">{t('work.allStatuses')}</option>{[...new Set([...tasks.map(v => v.snapshot.status), ...(status ? [status] : [])])].sort().map(s => <option key={s} value={s}>{statusLabel(s)}</option>)}</select>
      <select aria-label={t('work.owner')} value={owner} onChange={e => setOwner(e.currentTarget.value)}><option value="">{t('work.allOwners')}</option><option value="me">{t('work.me')}</option><option value="unassigned">{t('work.unassigned')}</option></select>
      {hasFilters && <button type="button" class="btn small" onClick={() => { setQuery(''); setStatus(''); setOwner(''); onClearBucket?.() }}>{t('queue.resetFilters')}</button>}
    </div>}
    {!ready && !tasks.length && <p role="status" class="hint">{t('common.loading')}</p>}
    {ready && !visible.length && <div class="board-empty">
      <div class="board-empty-icon" aria-hidden="true"><Icon name={tasks.length ? 'search' : 'list-checks'} size={24} /></div>
      <strong>{t(tasks.length ? 'work.noMatches' : 'work.emptyList')}</strong>
      {!tasks.length && <p class="board-empty-desc">{t('team.emptyDesc')}</p>}
      {hasFilters && <button type="button" class="btn small" onClick={() => { setQuery(''); setStatus(''); setOwner(''); onClearBucket?.() }}>{t('queue.resetFilters')}</button>}
      {!tasks.length && onCreate && <button type="button" class="btn primary" onClick={onCreate}><Icon name="plus" size={15} />{t('work.add')}</button>}
    </div>}
    {ready && visible.length > 0 && activeCount === 0 && !status && !bucketFilter && <div class="board-empty work-all-done"><Icon name="list-checks" size={24} /><strong>{t('work.allCaughtUp')}</strong></div>}
    {(['attention', 'in_progress', 'todo'] as const).map(bucket => {
      const items = sortTasksByUrgency(groups[bucket])
      if (!items.length) return null
      return <div class="work-bucket-group" data-bucket={bucket} key={bucket}>
        <h3 class="work-bucket-title"><span>{t(`work.bucket.${bucket}`)}</span><span class="space-count">{items.length}</span></h3>
        <div class="work-grid">{items.map(renderCard)}</div>
      </div>
    })}
    {groups.done.length > 0 && <details class="work-completed-section" open={status === 'done' || status === 'cancelled' || bucketFilter === 'done'}>
      <summary>{t('work.bucket.done')} <span class="space-count">{groups.done.length}</span></summary>
      <div class="work-grid">{groups.done.map(renderCard)}</div>
    </details>}
  </section>
}
