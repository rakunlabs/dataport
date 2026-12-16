<script lang="ts">
  import { t } from '@/lib/i18n/index.svelte';
  import { RefreshCw, CircleCheck, CircleX, Ban, Unplug, ChevronLeft, ChevronRight, ChevronsLeft, ChevronsRight, Copy } from '@lucide/svelte';
  import Page from '@/pages/admin/Page.svelte';
  import Modal from '@/lib/components/ui/Modal.svelte';
  import { api, qs } from '@/lib/api/client';
  import type { QueryLog } from '@/lib/api/types';
  import { admin, loadConnections, loadUsers } from '@/pages/admin/admin.svelte';
  import { errorMessage, toast } from '@/lib/stores/toast.svelte';
  import { formatDuration, formatTime } from '@/lib/helper/format';
  import { copyText } from '@/lib/helper/clipboard';

  const sizes = [50, 100, 200] as const;
  const sizeKey = 'dataport.logs.pageSize';
  let pageSize = $state<number>(sizes.find((s) => s === Number(localStorage.getItem(sizeKey))) ?? 50);

  let logs = $state<QueryLog[]>([]);
  let total = $state(0);
  let page = $state(0);
  const pages = $derived(Math.max(1, Math.ceil(total / pageSize)));

  let filter = $state({ user_id: '', connection_id: '', source: '', status: '', search: '' });
  // A time window: the last hour, day, week or month, or a custom range
  // between two local times.
  const ranges = ['', '1h', '24h', '7d', '30d', 'custom'] as const;
  const rangeMs: Record<string, number> = { '1h': 3600e3, '24h': 86400e3, '7d': 7 * 86400e3, '30d': 30 * 86400e3 };
  let range = $state<(typeof ranges)[number]>('');
  let from = $state('');
  let to = $state('');

  // Pages are counted up to the moment of the last refresh, so statements
  // run meanwhile do not shift the entries between pages.
  let snapshot = Date.now();

  function timeWindow() {
    const upTo = snapshot + 1;
    if (range === 'custom') {
      const f = from ? new Date(from).getTime() : 0;
      const tt = to ? new Date(to).getTime() : 0;
      return { from: f || undefined, to: tt ? Math.min(tt, upTo) : upTo };
    }
    return { from: range ? snapshot - rangeMs[range] : undefined, to: upTo };
  }

  let loading = $state(false);
  let selected = $state<QueryLog | null>(null);

  void Promise.all([loadUsers(), loadConnections()]).catch(() => {});

  // Only the page asked for last is shown, when filters change quickly.
  let loadSeq = 0;

  async function load() {
    const seq = ++loadSeq;
    loading = true;
    try {
      const res = await api.get<{ items: QueryLog[]; total: number }>(
        '/admin/logs' + qs({ ...filter, ...timeWindow(), limit: pageSize, offset: page * pageSize }),
      );
      if (seq !== loadSeq) return;
      logs = res.items;
      total = res.total;
      // The last page can disappear when the filter keeps fewer entries.
      if (page > 0 && page >= Math.ceil(total / pageSize)) {
        page = Math.max(0, Math.ceil(total / pageSize) - 1);
        void load();
      }
    } catch (e) {
      if (seq === loadSeq) toast(errorMessage(e), 'error');
    } finally {
      if (seq === loadSeq) loading = false;
    }
  }

  // Back to the first page with the newest entries.
  function reload() {
    snapshot = Date.now();
    page = 0;
    void load();
  }

  reload();

  let timer: ReturnType<typeof setTimeout>;
  function changed() {
    clearTimeout(timer);
    timer = setTimeout(reload, 250);
  }

  function goto(p: number) {
    const next = Math.min(pages - 1, Math.max(0, p));
    if (next === page) return;
    page = next;
    void load();
  }

  function setSize(e: Event) {
    const size = Number((e.currentTarget as HTMLSelectElement).value);
    // Keep the first entry shown on screen.
    page = Math.floor((page * pageSize) / size);
    pageSize = size;
    localStorage.setItem(sizeKey, String(size));
    void load();
  }

  const first = $derived(total ? page * pageSize + 1 : 0);
  const last = $derived(Math.min(total, page * pageSize + logs.length));

  // Index of the open entry in the page, for moving between entries.
  const at = $derived(selected ? logs.findIndex((l) => l.id === selected!.id) : -1);

  function step(d: number) {
    const next = logs[at + d];
    if (next) selected = next;
  }

  function onkeydown(e: KeyboardEvent) {
    if (!selected) return;
    if (e.key === 'ArrowDown' || e.key === 'j') step(1);
    else if (e.key === 'ArrowUp' || e.key === 'k') step(-1);
  }

  const statusLabel: Record<QueryLog['status'], string> = {
    get ok() {
      return t('admin.log.statusOk');
    },
    get error() {
      return t('admin.log.statusError');
    },
    get rejected() {
      return t('admin.log.statusRejected');
    },
    get unreachable() {
      return t('admin.log.statusUnreachable');
    },
  };
</script>

<svelte:window {onkeydown} />

{#snippet statusIcon(status: QueryLog['status'])}
  {#if status === 'ok'}<CircleCheck size={14} class="text-ok" />
  {:else if status === 'rejected'}<Ban size={14} class="text-warn" />
  {:else if status === 'unreachable'}<Unplug size={14} class="text-danger" />
  {:else}<CircleX size={14} class="text-danger" />{/if}
{/snippet}

<Page title={t('admin.logs')} description={t('admin.log.description')}>
  {#snippet actions()}
    <button class="btn-outline" onclick={reload}><RefreshCw size={14} class={loading ? 'animate-spin' : ''} /> {t('common.refresh')}</button>
  {/snippet}

  <div class="flex min-h-full flex-col">
    <div class="toolbar sticky top-0 z-[2] gap-2 overflow-x-auto px-4">
      <select class="input w-44 shrink-0" bind:value={filter.user_id} onchange={changed} aria-label={t('admin.log.user')}>
        <option value="">{t('admin.log.allUsers')}</option>
        {#each admin.users as u (u.id)}<option value={u.id}>{u.username}</option>{/each}
      </select>
      <select class="input w-48 shrink-0" bind:value={filter.connection_id} onchange={changed} aria-label={t('admin.log.connection')}>
        <option value="">{t('admin.log.allConnections')}</option>
        {#each admin.connections as c (c.id)}<option value={c.id}>{c.name}</option>{/each}
      </select>
      <select class="input w-36 shrink-0" bind:value={filter.status} onchange={changed} aria-label={t('admin.log.status')}>
        <option value="">{t('admin.log.allStatuses')}</option>
        <option value="ok">{t('admin.log.statusOk')}</option>
        <option value="error">{t('admin.log.statusError')}</option>
        <option value="rejected">{t('admin.log.statusRejected')}</option>
      </select>
      <select class="input w-32 shrink-0" bind:value={filter.source} onchange={changed} aria-label={t('admin.log.source')}>
        <option value="">{t('admin.log.allSources')}</option>
        <option value="web">{t('admin.log.sourceWeb')}</option>
        <option value="mcp">MCP</option>
      </select>
      <select class="input w-36 shrink-0" bind:value={range} onchange={changed} aria-label={t('admin.log.range')}>
        {#each ranges as r (r)}<option value={r}>{t(`admin.log.ranges.${r || 'all'}`)}</option>{/each}
      </select>
      {#if range === 'custom'}
        <input class="input w-48 shrink-0" type="datetime-local" bind:value={from} onchange={changed} max={to || undefined} aria-label={t('admin.log.from')} title={t('admin.log.from')} />
        <input class="input w-48 shrink-0" type="datetime-local" bind:value={to} onchange={changed} min={from || undefined} aria-label={t('admin.log.to')} title={t('admin.log.to')} />
      {/if}
      <input class="input min-w-40 flex-1" placeholder={t('admin.log.search')} bind:value={filter.search} oninput={changed} />
    </div>

    <table class="table table-fixed {loading && logs.length ? 'opacity-60' : ''}">
      <thead>
        <tr>
          <th class="w-8"></th>
          <th class="w-40">{t('admin.log.time')}</th>
          <th class="w-32">{t('admin.log.user')}</th>
          <th class="w-40">{t('admin.log.connection')}</th>
          <th>SQL</th>
          <th class="w-20 text-right">{t('admin.log.rows')}</th>
          <th class="w-20 text-right">{t('admin.log.duration')}</th>
        </tr>
      </thead>
      <tbody>
        {#each logs as l (l.id)}
          <tr class="cursor-pointer" onclick={() => (selected = l)}>
            <td title={statusLabel[l.status]}>{@render statusIcon(l.status)}</td>
            <td class="text-xs text-muted tabular-nums">{formatTime(l.created_at)}</td>
            <td class="truncate">{l.username}{#if l.source === 'mcp'} <span class="chip ml-1" title={t('admin.log.viaMcp')}>MCP</span>{/if}</td>
            <td class="truncate text-fg-2">{l.connection_name}</td>
            <td class="min-w-0">
              <div class="truncate font-mono text-xs">{l.sql}</div>
              {#if l.error}<div class="truncate text-xs text-danger">{l.error}</div>{/if}
            </td>
            <td class="text-right text-xs tabular-nums">{l.row_count}</td>
            <td class="text-right text-xs tabular-nums">{formatDuration(l.duration_ms)}</td>
          </tr>
        {:else}
          <tr><td colspan="7" class="h-24 text-center text-muted">{loading ? t('common.loading') : t('admin.log.empty')}</td></tr>
        {/each}
      </tbody>
    </table>

    <div class="sticky bottom-0 z-[2] mt-auto flex items-center gap-2 border-t border-line bg-panel px-4 py-1.5 text-xs text-muted">
      <select class="input h-[26px] w-auto text-xs" value={pageSize} onchange={setSize} aria-label={t('admin.log.pageSize')}>
        {#each sizes as s (s)}<option value={s}>{t('admin.log.perPage', { count: s })}</option>{/each}
      </select>
      <span class="flex-1"></span>
      <span class="tabular-nums">{t('pager.range', { from: first, to: last, total })}</span>
      <button class="icon-btn size-6" onclick={() => goto(0)} disabled={page === 0 || loading} title={t('admin.log.firstPage')} aria-label={t('admin.log.firstPage')}><ChevronsLeft size={14} /></button>
      <button class="icon-btn size-6" onclick={() => goto(page - 1)} disabled={page === 0 || loading} title={t('pager.previous')} aria-label={t('pager.previous')}><ChevronLeft size={14} /></button>
      <span class="tabular-nums">{t('pager.page', { page: page + 1, pages })}</span>
      <button class="icon-btn size-6" onclick={() => goto(page + 1)} disabled={page >= pages - 1 || loading} title={t('pager.next')} aria-label={t('pager.next')}><ChevronRight size={14} /></button>
      <button class="icon-btn size-6" onclick={() => goto(pages - 1)} disabled={page >= pages - 1 || loading} title={t('admin.log.lastPage')} aria-label={t('admin.log.lastPage')}><ChevronsRight size={14} /></button>
    </div>
  </div>
</Page>

{#if selected}
  {@const l = selected}
  <Modal title={t('admin.log.details')} onclose={() => (selected = null)} width="max-w-3xl">
    <dl class="mb-4 grid grid-cols-[auto_1fr_auto_1fr] gap-x-4 gap-y-1.5 text-sm">
      <dt class="text-muted">{t('admin.log.status')}</dt>
      <dd class="flex items-center gap-1.5">{@render statusIcon(l.status)} {statusLabel[l.status]}</dd>
      <dt class="text-muted">{t('admin.log.time')}</dt>
      <dd class="tabular-nums">{formatTime(l.created_at)}</dd>
      <dt class="text-muted">{t('admin.log.user')}</dt>
      <dd class="truncate">{l.username}</dd>
      <dt class="text-muted">{t('admin.log.source')}</dt>
      <dd>{l.source === 'mcp' ? 'MCP' : t('admin.log.sourceWeb')}</dd>
      <dt class="text-muted">{t('admin.log.connection')}</dt>
      <dd class="truncate">{l.connection_name}</dd>
      <dt class="text-muted">{t('admin.log.database')}</dt>
      <dd class="truncate">{l.database || t('common.none')}</dd>
      <dt class="text-muted">{t('admin.log.rows')}</dt>
      <dd class="tabular-nums">{l.row_count}</dd>
      <dt class="text-muted">{t('admin.log.duration')}</dt>
      <dd class="tabular-nums">{formatDuration(l.duration_ms)}</dd>
    </dl>

    <div class="mb-1 flex items-center justify-between">
      <span class="label mb-0">SQL</span>
      <button class="btn" onclick={() => copyText(l.sql)}><Copy size={13} /> {t('admin.log.copySql')}</button>
    </div>
    <pre class="max-h-[45vh] overflow-auto rounded-md border border-line bg-sunken p-3 font-mono text-xs whitespace-pre-wrap [overflow-wrap:anywhere]">{l.sql}</pre>

    {#if l.error}
      <p class="label mt-4">{t('admin.log.error')}</p>
      <pre class="max-h-[25vh] overflow-auto rounded-md border border-line bg-sunken p-3 font-mono text-xs whitespace-pre-wrap text-danger [overflow-wrap:anywhere]">{l.error}</pre>
    {/if}

    {#snippet footer()}
      <span class="mr-auto text-xs text-muted tabular-nums">{first + at} / {total}</span>
      <button class="btn-outline" onclick={() => step(-1)} disabled={at <= 0} title="↑"><ChevronLeft size={14} /> {t('admin.log.previousEntry')}</button>
      <button class="btn-outline" onclick={() => step(1)} disabled={at < 0 || at >= logs.length - 1} title="↓">{t('admin.log.nextEntry')} <ChevronRight size={14} /></button>
    {/snippet}
  </Modal>
{/if}
