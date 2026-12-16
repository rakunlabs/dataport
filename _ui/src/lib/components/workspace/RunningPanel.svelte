<script lang="ts">
  import { onDestroy } from 'svelte';
  import { t } from '@/lib/i18n/index.svelte';
  import { Square, ArrowUpRight, Undo2 } from '@lucide/svelte';
  import { api } from '@/lib/api/client';
  import type { RunInfo, TxInfo } from '@/lib/api/types';
  import { connection, ws } from '@/lib/stores/workspace.svelte';
  import { syncTxs } from '@/lib/stores/workspace/run';
  import { errorMessage, toast } from '@/lib/stores/toast.svelte';
  import { formatElapsed } from '@/lib/helper/format';
  import DbIcon from '@/lib/components/ui/DbIcon.svelte';

  let { search = '' }: { search?: string } = $props();

  // The user's runs and open transactions on every replica, read again
  // every two seconds while the panel is open.
  let runs = $state<RunInfo[]>([]);
  let txs = $state<TxInfo[]>([]);
  let loaded = $state(false);
  let now = $state(Date.now());
  let stopping = $state<Record<string, boolean>>({});

  // A failing poll shows its error once, not every two seconds, until the
  // list loads again.
  let lastError = '';

  export async function refresh() {
    try {
      const [r, x] = await Promise.all([api.get<RunInfo[]>('/queries'), api.get<TxInfo[]>('/tx')]);
      runs = r.sort((a, b) => a.started_at - b.started_at);
      txs = x.sort((a, b) => a.started_at - b.started_at);
      loaded = true;
      lastError = '';
    } catch (e) {
      const msg = errorMessage(e);
      if (msg !== lastError) toast(msg, 'error');
      lastError = msg;
    }
  }

  void refresh();
  const poll = setInterval(() => !document.hidden && void refresh(), 2000);
  const clock = setInterval(() => (now = Date.now()), 1000);
  onDestroy(() => {
    clearInterval(poll);
    clearInterval(clock);
  });

  const match = (sql: string, connId: string) => {
    const q = search.trim().toLowerCase();
    return !q || sql.toLowerCase().includes(q) || (connection(connId)?.name ?? '').toLowerCase().includes(q);
  };
  const shownRuns = $derived(runs.filter((r) => match(r.sql, r.connection_id)));
  const shownTxs = $derived(txs.filter((x) => match('', x.connection_id)));

  // The tab a run or transaction belongs to, when it is in this browser.
  const tabOfRun = (r: RunInfo) =>
    ws.tabs.find(
      (tab) =>
        tab.queryId === r.query_id ||
        (tab.result?.results ?? []).some((rs) => rs.pending?.queryId === r.query_id || rs.total?.queryId === r.query_id),
    );
  const tabOfTx = (x: TxInfo) => ws.tabs.find((tab) => tab.txId === x.tx_id);

  async function stop(r: RunInfo) {
    stopping[r.query_id] = true;
    try {
      await api.post(`/queries/${encodeURIComponent(r.query_id)}/cancel`);
      toast(t('running.stopped'), 'success', 1500);
    } catch (e) {
      toast(errorMessage(e), 'error');
    } finally {
      delete stopping[r.query_id];
      void refresh();
    }
  }

  async function rollback(x: TxInfo) {
    if (!confirm(t('running.rollbackConfirm', { count: x.statements }))) return;
    try {
      await api.post(`/connections/${x.connection_id}/tx`, { tx_id: x.tx_id, commit: false });
      toast(t('tx.rolledBack'), 'success', 1500);
      await syncTxs();
    } catch (e) {
      toast(errorMessage(e), 'error');
    } finally {
      void refresh();
    }
  }

  const sourceLabel = (s?: string) => (s && s !== 'web' ? s.toUpperCase() : '');
</script>

{#snippet connLabel(id: string)}
  {@const c = connection(id)}
  {#if c}<DbIcon type={c.db_type} size={12} />{/if}
  <span class="truncate">{c?.name ?? id}</span>
{/snippet}

{#if !loaded}
  <p class="px-4 py-8 text-center text-xs text-muted">{t('common.loading')}</p>
{:else}
  <div class="px-3 pt-2 pb-1 text-2xs font-medium tracking-wide text-muted uppercase">{t('running.queries')} · {shownRuns.length}</div>
  {#each shownRuns as r (r.query_id + r.started_at)}
    {@const tab = tabOfRun(r)}
    <div class="border-b border-line-soft px-3 py-2">
      <div class="mb-1 flex items-center gap-1.5 text-xs text-muted">
        <span class="size-1.5 shrink-0 animate-pulse rounded-full bg-accent" aria-hidden="true"></span>
        {@render connLabel(r.connection_id)}
        {#if sourceLabel(r.source)}<span class="shrink-0 rounded bg-hover px-1 text-2xs">{sourceLabel(r.source)}</span>{/if}
        <span class="ml-auto shrink-0 font-mono text-fg tabular-nums" title={new Date(r.started_at).toLocaleString()}>{formatElapsed(now - r.started_at)}</span>
      </div>
      <pre class="line-clamp-4 font-mono text-xs whitespace-pre-wrap [overflow-wrap:anywhere] [word-break:normal] text-fg">{r.sql || '—'}</pre>
      <div class="mt-1.5 flex gap-1">
        <button class="btn h-6 px-2 text-xs text-danger" onclick={() => stop(r)} disabled={stopping[r.query_id]}>
          <Square size={11} />
          {t('running.stop')}
        </button>
        {#if tab}
          <button class="btn h-6 px-2 text-xs" onclick={() => (ws.activeId = tab.id)}><ArrowUpRight size={12} /> {t('running.goToTab')}</button>
        {/if}
      </div>
    </div>
  {:else}
    <p class="px-4 py-4 text-center text-xs text-muted">{t('running.none')}</p>
  {/each}

  {#if shownTxs.length}
    <div class="px-3 pt-3 pb-1 text-2xs font-medium tracking-wide text-muted uppercase">{t('running.transactions')} · {shownTxs.length}</div>
    {#each shownTxs as x (x.tx_id)}
      {@const tab = tabOfTx(x)}
      <div class="border-b border-line-soft px-3 py-2">
        <div class="flex items-center gap-1.5 text-xs text-muted">
          {@render connLabel(x.connection_id)}
          <span class="ml-auto shrink-0 font-mono text-fg tabular-nums" title={new Date(x.started_at).toLocaleString()}>{formatElapsed(now - x.started_at)}</span>
        </div>
        <p class="mt-1 text-xs text-muted">
          {t('running.txInfo', { count: x.statements, idle: formatElapsed(now - x.last_used_at) })}
        </p>
        <div class="mt-1.5 flex gap-1">
          <button class="btn h-6 px-2 text-xs" onclick={() => rollback(x)}><Undo2 size={12} /> {t('running.rollback')}</button>
          {#if tab}
            <button class="btn h-6 px-2 text-xs" onclick={() => (ws.activeId = tab.id)}><ArrowUpRight size={12} /> {t('running.goToTab')}</button>
          {/if}
        </div>
      </div>
    {/each}
  {/if}
{/if}
