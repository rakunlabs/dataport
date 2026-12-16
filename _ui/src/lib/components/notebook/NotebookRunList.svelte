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
  let loading = $state(false);
  let status = $state('');
  let source = $state('');
  let mine = $state(false);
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
      const list = await nb.listAllNotebookRuns({ notebook: notebook || undefined, status: status || undefined, source: source || undefined, q: filter.trim() || undefined, mine, limit: pageSize, offset });
      if (mySeq === seq) runs = list;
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
    return () => clearInterval(poll);
  });

  $effect(() => {
    void [status, source, mine, filter];
    untrack(() => { offset = 0; void loadRuns(); });
  });

  async function cancel(r: NotebookRun) {
    try { await nb.cancelNotebookRun(r.notebook_id, r.id); await loadRuns(); } catch (e) { toast(errorMessage(e), 'error'); }
  }
  function toggle(id: string) {
    const next = new Set(open);
    if (next.has(id)) next.delete(id); else next.add(id);
    open = next;
  }
  const elapsed = (r: NotebookRun) => (r.status === 'running' ? Math.max(0, now - r.created_at) : r.info.duration_ms ?? r.updated_at - r.created_at);
  const cellElapsed = (c: NotebookCellResult) => (c.status === 'running' && c.started_at ? Math.max(0, now - c.started_at) : c.duration_ms);
  const statusKey = (s: string) => `notebook.${s === 'preview' ? 'previewStatus' : s}`;
  const runningCell = (r: NotebookRun) => r.info.cells?.find((c) => c.status === 'running');
  const doneCells = (r: NotebookRun) => r.info.cells?.filter((c) => c.status !== 'running').length ?? 0;
</script>

{#snippet icon(s: string)}
  {#if s === 'running'}<LoaderCircle size={13} class="shrink-0 animate-spin text-accent" />
  {:else if s === 'completed'}<CircleCheck size={13} class="shrink-0 text-ok" />
  {:else if s === 'failed'}<CircleX size={13} class="shrink-0 text-danger" />
  {:else if s === 'preview'}<Eye size={13} class="shrink-0 text-accent" />
  {:else if s === 'confirmation_required'}<ShieldAlert size={13} class="shrink-0 text-warn" />
  {:else}<CircleSlash size={13} class="shrink-0 text-faint" />{/if}
{/snippet}

<div class="flex h-full min-h-0 flex-col">
  <div class="toolbar overflow-x-auto">
    <select class="input w-auto text-xs" bind:value={status} aria-label={t('runs.status')}>
      <option value="">{t('runs.allStatuses')}</option>
      {#each ['running', 'completed', 'failed', 'cancelled', 'confirmation_required', 'preview'] as s}<option value={s}>{t(statusKey(s))}</option>{/each}
    </select>
    <select class="input w-auto text-xs" bind:value={source} aria-label={t('runs.source')}>
      <option value="">{t('runs.allSources')}</option>
      {#each ['notebook', 'schedule', 'endpoint', 'mcp'] as s}<option value={s}>{t(`runs.from.${s}`)}</option>{/each}
    </select>
    <label class="flex shrink-0 items-center gap-1.5 px-1 text-xs"><input type="checkbox" bind:checked={mine} />{t('runs.mine')}</label>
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
            <tr class="cursor-pointer border-b border-line-soft hover:bg-hover {expanded ? 'bg-panel' : ''}" onclick={() => toggle(r.id)}>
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
                    {#if r.info.error}<span class="text-danger">{r.info.error}</span>{/if}
                  </div>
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
                        {#each r.info.cells as c, i}
                          <tr class="border-t border-line-soft">
                            <td class="py-1 pr-3 text-faint tabular-nums">{i + 1}</td>
                            <td class="py-1 pr-3 font-mono">{c.path}</td>
                            <td class="py-1 pr-3 text-muted">{c.connection || '—'}</td>
                            <td class="py-1 pr-3"><span class="flex items-center gap-1.5 {c.status === 'failed' ? 'text-danger' : ''}" title={c.error}>{@render icon(c.status)}{t(statusKey(c.status))}</span></td>
                            <td class="py-1 pr-3 text-right tabular-nums">{c.rows ?? '—'}</td>
                            <td class="py-1 text-right font-mono tabular-nums">{formatDuration(cellElapsed(c))}</td>
                          </tr>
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

  {#if offset > 0 || runs.length === pageSize}
    <div class="flex shrink-0 items-center gap-2 border-t border-line px-3 py-1.5">
      <button class="btn" disabled={offset === 0 || loading} onclick={() => { offset = Math.max(0, offset - pageSize); void loadRuns(); }} aria-label={t('notebook.previous')}><ChevronRight size={13} class="rotate-180" /></button>
      <button class="btn" disabled={runs.length < pageSize || loading} onclick={() => { offset += pageSize; void loadRuns(); }} aria-label={t('notebook.next')}><ChevronRight size={13} /></button>
    </div>
  {/if}
</div>
