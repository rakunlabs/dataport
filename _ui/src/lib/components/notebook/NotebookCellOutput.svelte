<script lang="ts" module>
  // Heights the user dragged an output to and folded outputs, by cell id,
  // kept while the page is open.
  const heights = new Map<string, number>();
  const folded = new Set<string>();
</script>

<script lang="ts">
  import { untrack } from 'svelte';
  import { CircleCheck, CircleX, CircleSlash, LoaderCircle, Eye, ShieldAlert, Code, ChevronDown, ChevronRight, X } from '@lucide/svelte';
  import type { NotebookCell, NotebookCellResult } from '@/lib/api/notebooks';
  import type { Tab } from '@/lib/stores/workspace.svelte';
  import { t } from '@/lib/i18n/index.svelte';
  import { formatDuration } from '@/lib/helper/format';
  import { drag } from '@/lib/helper/drag';
  import ResultPanel from '@/lib/components/result/ResultPanel.svelte';

  let { tab, cell, out, onclear }: { tab: Tab; cell: NotebookCell; out: NotebookCellResult; onclear: () => void } = $props();

  // The result panel works on a tab of its own, so switching its result or
  // layout leaves the notebook tab alone.
  let view = $state<Tab | null>(null);
  $effect(() => {
    const result = out.result;
    const connectionId = cell.connection_id;
    untrack(() => {
      view = result ? { ...tab, kind: 'query', connectionId, running: false, error: '', result, activeResult: 0, layout: 'grid', resultsMinimized: false } : null;
    });
  });

  let collapsed = $state(untrack(() => folded.has(cell.id)));
  let showSql = $state(false);
  let height = $state(untrack(() => heights.get(cell.id) ?? 0));

  const sets = $derived(out.result?.results ?? []);
  const only = $derived(sets.length === 1 ? sets[0] : undefined);
  // A single empty or row-count result reads in one line.
  const compact = $derived(!!only && !only.error && (only.kind === 'exec' || !only.rows?.length));
  const active = $derived(view?.result?.results[view.activeResult]);
  // Fit the rows shown, up to a height that leaves room for the next cell.
  // Result tabs and footer take 30 and 28 pixels, the grid header 28 and
  // each row 26, with room for a horizontal scrollbar.
  const natural = $derived.by(() => {
    const body = active?.kind === 'rows' && !active.error ? 28 + Math.max(2, active.rows?.length ?? 0) * 26 + 14 : 140;
    return Math.min(380, Math.max(140, 30 + body + 28));
  });
  // Closing the results in the panel clears the output.
  $effect(() => {
    if (view && !view.result) untrack(onclear);
  });
  const panelHeight = $derived(height || natural);
  const status = $derived(out.status === 'preview' ? 'previewStatus' : out.status);
  const failed = $derived(out.status === 'failed' || !!out.error);
  const summary = $derived.by(() => {
    if (!sets.length) return '';
    if (sets.length > 1) return t('notebook.resultSets', { count: sets.length });
    if (only?.kind === 'rows') return t('result.rows', { count: only.rows?.length ?? 0 }) + (only.truncated ? ` · ${t('result.truncated')}` : '');
    return t('result.affected', { count: only?.rows_affected ?? 0 });
  });

  function toggle() {
    collapsed = !collapsed;
    if (collapsed) folded.add(cell.id);
    else folded.delete(cell.id);
  }
  function resize(e: PointerEvent) {
    const start = panelHeight;
    drag(e, (_, dy) => (height = Math.min(1200, Math.max(100, start + dy))), () => heights.set(cell.id, height));
  }
</script>

<div class="isolate border-b border-line bg-bg">
  <div class="flex h-7 items-center gap-1.5 border-l-2 pr-1 pl-2 text-xs {failed ? 'border-danger' : out.status === 'completed' ? 'border-ok' : 'border-line'}">
    <button class="flex min-w-0 flex-1 items-center gap-1.5 text-left" onclick={toggle} aria-expanded={!collapsed} title={t(collapsed ? 'notebook.outputExpand' : 'notebook.outputCollapse')}>
      {#if collapsed}<ChevronRight size={13} class="shrink-0 text-faint" />{:else}<ChevronDown size={13} class="shrink-0 text-faint" />{/if}
      {#if failed}<CircleX size={13} class="shrink-0 text-danger" />
      {:else if out.status === 'running'}<LoaderCircle size={13} class="shrink-0 animate-spin text-accent" />
      {:else if out.status === 'preview'}<Eye size={13} class="shrink-0 text-accent" />
      {:else if out.status === 'confirmation_required'}<ShieldAlert size={13} class="shrink-0 text-warn" />
      {:else if out.status === 'skipped' || out.status === 'cancelled'}<CircleSlash size={13} class="shrink-0 text-faint" />
      {:else}<CircleCheck size={13} class="shrink-0 text-ok" />{/if}
      <span class={failed ? 'text-danger' : 'text-fg-2'}>{t(`notebook.${status}`)}</span>
      {#if summary}<span class="truncate text-muted">· {summary}</span>{/if}
      <span class="shrink-0 font-mono text-faint tabular-nums">{formatDuration(out.duration_ms)}</span>
    </button>
    {#if out.sql}
      <button class="icon-btn size-6" aria-pressed={showSql} onclick={() => (showSql = !showSql)} title={t('notebook.renderedSql')} aria-label={t('notebook.renderedSql')}><Code size={13} /></button>
    {/if}
    <button class="icon-btn size-6" onclick={onclear} title={t('notebook.clearOutput')} aria-label={t('notebook.clearOutput')}><X size={13} /></button>
  </div>

  {#if !collapsed}
    {#if showSql && out.sql}
      <pre class="max-h-48 overflow-auto border-t border-line-soft bg-panel px-3 py-2 font-mono text-xs text-fg-2">{out.sql}{out.args?.length ? '\n-- ' + JSON.stringify(out.args) : ''}</pre>
    {/if}
    {#if out.error}
      <pre class="max-h-48 overflow-auto border-t border-danger/20 bg-danger-soft px-3 py-2 font-mono text-xs whitespace-pre-wrap text-danger">{out.error}</pre>
    {/if}
    {#if compact && only}
      {#if only.kind === 'rows'}
        <p class="flex min-w-0 items-center gap-2 border-t border-line-soft px-3 py-1.5 text-xs text-muted">
          <span class="shrink-0">{t('result.noRows')}</span>
          {#if only.columns?.length}<span class="truncate font-mono text-faint" title={only.columns.map((c) => c.name).join(', ')}>{only.columns.map((c) => c.name).join(', ')}</span>{/if}
        </p>
      {/if}
    {:else if view}
      <div class="border-t border-line-soft" style={view.resultsMinimized ? '' : `height:${panelHeight}px`}><ResultPanel tab={view} detached /></div>
      <div class="{view.resultsMinimized ? 'hidden' : ''} h-1.5 cursor-row-resize border-t border-line-soft transition-colors hover:bg-accent/50" onpointerdown={resize} ondblclick={() => { height = 0; heights.delete(cell.id); }} role="separator" aria-orientation="horizontal" aria-label={t('notebook.resizeOutput')} title={t('notebook.resizeOutput')}></div>
    {/if}
  {/if}
</div>
