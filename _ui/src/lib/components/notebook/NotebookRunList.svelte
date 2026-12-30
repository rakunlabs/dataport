<script lang="ts">
  import { onMount, untrack } from 'svelte';
  import { RefreshCw, Square, ChevronRight, ChevronDown, CircleCheck, CircleX, CircleSlash, LoaderCircle, Eye, ShieldAlert } from '@lucide/svelte';
  import * as nb from '@/lib/api/notebooks';
  import type { NotebookRun, NotebookCellResult } from '@/lib/api/notebooks';
  import { fmtDateTime, t } from '@/lib/i18n/index.svelte';
  import { errorMessage, toast } from '@/lib/stores/toast.svelte';
  import { formatDuration } from '@/lib/helper/format';
  import { openNotebook } from '@/lib/stores/workspace.svelte';
  import { session } from '@/lib/stores/session.svelte';

  // Notebook runs as a table, like saz's process list: what runs now, who
  // started it and from where, and how long each cell took. With notebook
  // set it lists that notebook's runs only.
  let { notebook = '', filter = '', canCancel = true }: { notebook?: string; filter?: string; canCancel?: boolean } = $props();

  const pageSize = 50;
  let runs = $state<NotebookRun[]>([]);
  let more = $state(false);
  let loading = $state(false);
  let status = $state('');
  let source = $state('');
  let mine = $state(false);
  // Who ran it, by part of the username, and when it started: the last
  // hour, day or week, or a custom range between two local times. Runs are
  // kept for 14 days.
  let user = $state('');
  let userQuery = $state('');
  const ranges = ['', '1h', '24h', '7d', 'custom'] as const;
  const rangeMs: Record<string, number> = { '1h': 3600e3, '24h': 86400e3, '7d': 7 * 86400e3 };
  let range = $state<(typeof ranges)[number]>('');
  let from = $state('');
  let to = $state('');
  let userTimer: ReturnType<typeof setTimeout>;
  function onuser() {
    clearTimeout(userTimer);
    userTimer = setTimeout(() => (userQuery = user.trim()), 250);
  }
  function timeWindow() {
    if (range === 'custom') {
      const f = from ? new Date(from).getTime() : 0;
      const tt = to ? new Date(to).getTime() : 0;
      return { from: f || undefined, to: tt || undefined };
    }
    return range ? { from: Date.now() - rangeMs[range] } : {};
  }
  const filtered = $derived(!!(status || source || mine || userQuery || range));
  function clearFilters() {
    status = source = user = userQuery = from = to = '';
    range = '';
    mine = false;
  }
  let offset = $state(0);
  let open = $state(new Set<string>());
  let now = $state(Date.now());

  // Only the page asked for last is shown: a poll must not land after the
  // user moved to another page or filter.
  let seq = 0;
  export async function loadRuns() {
    const mySeq = ++seq;
    loading = true;
    try {
      const res = await nb.listAllNotebookRuns({
        notebook: notebook || undefined,
        status: status || undefined,
        source: source || undefined,
        q: filter.trim() || undefined,
        user: (!mine && userQuery) || undefined,
        ...timeWindow(),
        mine,
        limit: pageSize,
        offset,
      });
      if (mySeq !== seq) return;
      // Runs expire: a page left empty steps back to the last one with runs.
      if (!res.items.length && offset > 0) {
        offset = Math.max(0, offset - pageSize);
        void loadRuns();
        return;
      }
      runs = res.items;
      more = res.more;
      runs.forEach(loadDetails);
    } catch (e) {
      if (mySeq === seq) toast(errorMessage(e), 'error');
    } finally {
      if (mySeq === seq) loading = false;
    }
  }

  onMount(() => {
    const poll = setInterval(() => {
      now = Date.now();
      if (runs.some((r) => r.status === 'running')) void loadRuns();
    }, 2000);
    return () => {
      clearInterval(poll);
      clearTimeout(userTimer);
    };
  });

  $effect(() => {
    void [status, source, mine, filter, userQuery, range, from, to];
    untrack(() => { offset = 0; void loadRuns(); });
  });

  async function cancel(r: NotebookRun) {
    try { await nb.cancelNotebookRun(r.notebook_id, r.id); await loadRuns(); } catch (e) { toast(errorMessage(e), 'error'); }
  }
  // Why a run failed and what its programs printed, read for the open runs
  // until they ended; others' runs do not tell.
  let details = $state<Record<string, nb.NotebookRunDetails>>({});
  function loadDetails(r: NotebookRun) {
    if (!open.has(r.id) || (details[r.id] && details[r.id].status !== 'running') || !(r.user_id === session.user?.id || session.user?.role === 'admin')) return;
    nb.getNotebookRunDetails(r.notebook_id, r.id).then((d) => (details[r.id] = d), () => {});
  }
  function toggleRun(r: NotebookRun) {
    toggle(r.id);
    loadDetails(r);
  }
  function toggle(id: string) {
    const next = new Set(open);
    if (next.has(id)) next.delete(id); else next.add(id);
    open = next;
  }
  const elapsed = (r: NotebookRun) => (r.status === 'running' ? Math.max(0, now - r.created_at) : r.info.duration_ms ?? r.updated_at - r.created_at);
  const cellElapsed = (c: NotebookCellResult) => (c.status === 'running' && c.started_at ? Math.max(0, now - c.started_at) : c.duration_ms);
  const statusKey = (s: string) => `notebook.${s === 'preview' ? 'previewStatus' : s}`;
  const runningCell = (r: NotebookRun) => r.info.cells?.findLast((c) => c.status === 'running');
  const doneCells = (r: NotebookRun) => r.info.cells?.filter((c) => c.status !== 'running' && !c.called_by).length ?? 0;
  // The cells a program ran are listed under it. They finish before it does,
  // so a run cut off may have some without their program.
  function groups(r: NotebookRun): { cell: NotebookCellResult; calls: NotebookCellResult[] }[] {
    const cells = r.info.cells ?? [];
    const own = cells.filter((c) => !c.called_by);
    for (const c of cells) if (c.called_by && !own.some((o) => o.path === c.called_by)) own.push({ path: c.called_by, status: r.status, duration_ms: 0 });
    return own.map((cell) => ({ cell, calls: cells.filter((c) => c.called_by === cell.path) }));
  }
</script>

{#snippet icon(s: string)}
  {#if s === 'running'}<LoaderCircle size={13} class="shrink-0 animate-spin text-accent" />
  {:else if s === 'completed'}<CircleCheck size={13} class="shrink-0 text-ok" />
  {:else if s === 'failed'}<CircleX size={13} class="shrink-0 text-danger" />
  {:else if s === 'preview'}<Eye size={13} class="shrink-0 text-accent" />
  {:else if s === 'confirmation_required'}<ShieldAlert size={13} class="shrink-0 text-warn" />
  {:else}<CircleSlash size={13} class="shrink-0 text-faint" />{/if}
{/snippet}

{#snippet cellColumns(c: NotebookCellResult)}
  <td class="py-1 pr-3 text-muted">{c.connection || '—'}</td>
  <td class="py-1 pr-3"><span class="flex items-center gap-1.5 {c.status === 'failed' ? 'text-danger' : ''}" title={c.error}>{@render icon(c.status)}{t(statusKey(c.status))}</span></td>
  <td class="py-1 pr-3 text-right tabular-nums">{c.rows ?? '—'}
    {#if c.batches}<span class="block text-faint">{t('runs.batches', { n: c.batches })}</span>{/if}
    {#if c.http}<span class="block {c.http.failed ? 'text-danger' : 'text-faint'}" title={(c.http.batches ?? []).map((b, n) => `${n + 1}: ${b.status || '—'} · ${b.rows} · ${b.duration_ms} ms`).join('\n')}>{t('runs.requests', { n: c.http.requests, failed: c.http.failed })}</span>{/if}
  </td>
  <td class="py-1 text-right font-mono tabular-nums">{formatDuration(cellElapsed(c))}</td>
{/snippet}

<div class="flex h-full min-h-0 flex-col">
  <div class="toolbar overflow-x-auto">
    <select class="input w-auto shrink-0 text-xs" bind:value={status} aria-label={t('runs.status')}>
      <option value="">{t('runs.allStatuses')}</option>
      {#each ['running', 'completed', 'failed', 'cancelled', 'confirmation_required', 'preview'] as s}<option value={s}>{t(statusKey(s))}</option>{/each}
    </select>
    <select class="input w-auto shrink-0 text-xs" bind:value={source} aria-label={t('runs.source')}>
      <option value="">{t('runs.allSources')}</option>
      {#each ['notebook', 'schedule', 'endpoint', 'mcp'] as s}<option value={s}>{t(`runs.from.${s}`)}</option>{/each}
    </select>
    <label class="flex shrink-0 items-center gap-1.5 px-1 text-xs"><input type="checkbox" bind:checked={mine} />{t('runs.mine')}</label>
    {#if !mine}
      <input class="input h-[26px] w-36 shrink-0 text-xs" placeholder={t('runs.userFilter')} aria-label={t('runs.user')} bind:value={user} oninput={onuser} />
    {/if}
    <select class="input w-auto shrink-0 text-xs" bind:value={range} aria-label={t('runs.started')}>
      {#each ranges as r (r)}<option value={r}>{t(`admin.log.ranges.${r || 'all'}`)}</option>{/each}
    </select>
    {#if range === 'custom'}
      <input class="input h-[26px] w-44 shrink-0 text-xs" type="datetime-local" bind:value={from} max={to || undefined} aria-label={t('admin.log.from')} title={t('admin.log.from')} />
      <input class="input h-[26px] w-44 shrink-0 text-xs" type="datetime-local" bind:value={to} min={from || undefined} aria-label={t('admin.log.to')} title={t('admin.log.to')} />
    {/if}
    {#if filtered}
      <button class="btn shrink-0 text-xs" onclick={clearFilters}>{t('runs.clearFilters')}</button>
    {/if}
    <div class="flex-1"></div>
    <span class="shrink-0 text-xs text-faint" title={t('notebook.historyHint')}>{t('runs.retention')}</span>
    <button class="icon-btn" onclick={loadRuns} disabled={loading} title={t('common.refresh')} aria-label={t('common.refresh')}><RefreshCw size={14} class={loading ? 'animate-spin' : ''} /></button>
  </div>

  <div class="min-h-0 flex-1 overflow-auto">
    {#if !runs.length && !loading}
      <p class="p-4 text-sm text-muted">{t('notebook.noRuns')}</p>
    {:else}
      <table class="w-full min-w-[52rem] text-left text-xs">
        <thead class="sticky top-0 z-[1] bg-panel text-muted">
          <tr class="border-b border-line">
            <th class="w-6"></th>
            <th class="px-2 py-2 font-normal">{t('runs.status')}</th>
            {#if !notebook}<th class="px-2 py-2 font-normal">{t('schedule.notebook')}</th>{/if}
            <th class="px-2 py-2 font-normal">{t('runs.user')}</th>
            <th class="px-2 py-2 font-normal">{t('runs.source')}</th>
            <th class="px-2 py-2 font-normal">{t('runs.progress')}</th>
            <th class="px-2 py-2 font-normal">{t('notebook.started')}</th>
            <th class="px-2 py-2 text-right font-normal">{t('runs.duration')}</th>
            <th class="w-20"></th>
          </tr>
        </thead>
        <tbody>
          {#each runs as r (r.id)}
            {@const expanded = open.has(r.id)}
            {@const current = runningCell(r)}
            <tr class="cursor-pointer border-b border-line-soft hover:bg-hover {expanded ? 'bg-panel' : ''}" onclick={() => toggleRun(r)}>
              <td class="pl-2 text-faint">{#if expanded}<ChevronDown size={13} />{:else}<ChevronRight size={13} />{/if}</td>
              <td class="px-2 py-1.5"><span class="flex items-center gap-1.5 {r.status === 'failed' ? 'text-danger' : ''}">{@render icon(r.status)}{t(statusKey(r.status))}</span></td>
              {#if !notebook}
                <td class="max-w-56 px-2 py-1.5">
                  <button class="block max-w-full truncate text-left font-medium hover:underline" onclick={(e) => { e.stopPropagation(); openNotebook(r.notebook_id); }} title={r.notebook_path}>{r.notebook_name || r.notebook_path}</button>
                </td>
              {/if}
              <td class="px-2 py-1.5 text-fg-2">{r.user_id === session.user?.id ? t('notebook.you') : r.username || '—'}</td>
              <td class="px-2 py-1.5"><span class="chip">{t(`runs.from.${r.source}`)}</span></td>
              <td class="max-w-64 px-2 py-1.5 text-muted">
                {#if current}
                  <span class="block truncate" title={current.connection}><span class="font-mono text-fg-2">{current.path}</span>{#if current.connection} · {current.connection}{/if}</span>
                {:else}
                  {t('runs.cells', { count: doneCells(r) })}
                {/if}
              </td>
              <td class="px-2 py-1.5 whitespace-nowrap text-muted">{fmtDateTime(r.created_at)}</td>
              <td class="px-2 py-1.5 text-right font-mono whitespace-nowrap tabular-nums">{formatDuration(elapsed(r))}</td>
              <td class="px-2 py-1 text-right">
                {#if r.status === 'running' && canCancel && (r.user_id === session.user?.id || session.user?.role === 'admin')}
                  <button class="btn h-6 px-1.5 text-xs text-danger" disabled={r.cancel_requested} onclick={(e) => { e.stopPropagation(); void cancel(r); }}><Square size={10} fill="currentColor" />{t('query.stop')}</button>
                {/if}
              </td>
            </tr>
            {#if expanded}
              <tr class="border-b border-line bg-panel">
                <td></td>
                <td colspan={notebook ? 7 : 8} class="px-2 pt-1 pb-3">
                  <div class="mb-2 flex flex-wrap gap-x-4 gap-y-1 text-faint">
                    <span>{t('notebook.version')} {r.version}</span>
                    <span class="font-mono">{r.id}</span>
                    {#if r.info.error && !details[r.id]?.errors?.length}<span class="text-danger">{r.info.error}</span>{/if}
                  </div>
                  {#each details[r.id]?.errors ?? [] as e}
                    <pre class="mb-2 max-h-40 max-w-4xl overflow-auto border-l-2 border-danger bg-danger-soft px-2 py-1 font-mono text-xs whitespace-pre-wrap text-danger">{e.cell}: {e.error}</pre>
                  {/each}
                  {#if details[r.id]?.output?.length}
                    <p class="mb-1 text-faint">{t('runs.output')}</p>
                    <div class="mb-2 max-h-60 max-w-4xl overflow-auto border border-line bg-bg px-2 py-1 font-mono text-xs">
                      {#each details[r.id].output ?? [] as line}<div class="flex gap-2"><span class="shrink-0 text-faint tabular-nums" title={line.cell}>{line.at ? new Date(line.at).toLocaleTimeString() : ''}</span><span class="min-w-0 break-words whitespace-pre-wrap">{line.text}</span></div>{/each}
                    </div>
                  {/if}
                  {#if r.info.cells?.length}
                    <table class="w-full max-w-4xl text-xs">
                      <thead class="text-faint">
                        <tr>
                          <th class="py-1 pr-3 text-left font-normal">#</th>
                          <th class="py-1 pr-3 text-left font-normal">{t('notebook.path')}</th>
                          <th class="py-1 pr-3 text-left font-normal">{t('notebook.connection')}</th>
                          <th class="py-1 pr-3 text-left font-normal">{t('runs.status')}</th>
                          <th class="py-1 pr-3 text-right font-normal">{t('runs.rows')}</th>
                          <th class="py-1 text-right font-normal">{t('runs.duration')}</th>
                        </tr>
                      </thead>
                      <tbody>
                        {#each groups(r) as g, i}
                          {@const key = `${r.id}/${g.cell.path}`}
                          {@const calls = g.calls.length + (g.cell.omitted ?? 0)}
                          {@const failed = g.calls.filter((c) => c.status === 'failed').length}
                          <tr class="border-t border-line-soft">
                            <td class="py-1 pr-3 text-faint tabular-nums">{i + 1}</td>
                            <td class="py-1 pr-3 font-mono">
                              {#if calls}
                                <button class="flex items-center gap-1 text-left hover:underline" aria-expanded={open.has(key)} onclick={() => toggle(key)}>
                                  {#if open.has(key)}<ChevronDown size={12} class="shrink-0" />{:else}<ChevronRight size={12} class="shrink-0" />{/if}{g.cell.path}
                                  <span class="chip font-sans {failed ? 'text-danger' : ''}">{t('runs.calls', { n: calls, failed })}</span>
                                </button>
                              {:else}{g.cell.path}{/if}
                            </td>
                            {@render cellColumns(g.cell)}
                          </tr>
                          {#if calls && open.has(key)}
                            {#if g.cell.omitted}<tr class="border-t border-line-soft"><td></td><td colspan="5" class="py-1 pl-4 text-faint">… +{g.cell.omitted}</td></tr>{/if}
                            {#each g.calls as c, n}
                              <tr class="border-t border-line-soft">
                                <td class="py-1 pr-3 text-right text-faint tabular-nums">{(g.cell.omitted ?? 0) + n + 1}</td>
                                <td class="py-1 pr-3 pl-4 font-mono">{c.path === '@email' ? t('notebook.emailStep') : c.path}</td>
                                {@render cellColumns(c)}
                              </tr>
                            {/each}
                          {/if}
                        {/each}
                      </tbody>
                    </table>
                  {:else}
                    <p class="text-muted">{t('runs.noCells')}</p>
                  {/if}
                </td>
              </tr>
            {/if}
          {/each}
        </tbody>
      </table>
    {/if}
  </div>

  {#if offset > 0 || more}
    <div class="flex shrink-0 items-center justify-end gap-2 border-t border-line px-3 py-1.5 text-xs text-muted">
      <button class="icon-btn size-6" disabled={offset === 0 || loading} onclick={() => { offset = Math.max(0, offset - pageSize); void loadRuns(); }} title={t('notebook.previous')} aria-label={t('notebook.previous')}><ChevronRight size={14} class="rotate-180" /></button>
      <span class="tabular-nums">{t('runs.page', { page: offset / pageSize + 1 })}</span>
      <button class="icon-btn size-6" disabled={!more || loading} onclick={() => { offset += pageSize; void loadRuns(); }} title={t('notebook.next')} aria-label={t('notebook.next')}><ChevronRight size={14} /></button>
    </div>
  {/if}
</div>
