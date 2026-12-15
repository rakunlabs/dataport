<script lang="ts">
  // A collection of a vector database: browse its points with a payload
  // filter, or find the points nearest to a vector or to a stored point.
  // Writable connections also add, replace and delete points.
  import { onMount, untrack } from 'svelte';
  import { t } from '@/lib/i18n/index.svelte';
  import { Boxes, ChevronDown, ChevronRight, Copy, Hash, LoaderCircle, Plus, RefreshCw, Search, Trash2, TriangleAlert, ListFilter } from '@lucide/svelte';
  import Modal from '@/lib/components/ui/Modal.svelte';
  import JsonEditor from '@/lib/components/editor/JsonEditor.svelte';
  import JsonTree from '@/lib/components/result/json/JsonTree.svelte';
  import { ApiError } from '@/lib/api/client';
  import { vectorApi } from '@/lib/api/vector';
  import type { VectorCollection, VectorPoint } from '@/lib/api/types';
  import { connection, type Tab } from '@/lib/stores/workspace.svelte';
  import { withCredentials } from '@/lib/stores/credentials.svelte';
  import { confirmAsked } from '@/lib/stores/confirm.svelte';
  import { errorMessage, toast } from '@/lib/stores/toast.svelte';
  import { copyText } from '@/lib/helper/clipboard';
  import { vectorFilter } from '@/lib/helper/databases';

  let { tab }: { tab: Tab } = $props();

  const conn = $derived(connection(tab.connectionId));
  const filterForm = $derived(vectorFilter(conn?.db_type ?? ''));
  const writable = $derived(!!conn && !conn.read_only);
  const name = $derived(tab.table);

  // The queries and results live on the tab, so switching tabs keeps them.
  // The workspace mounts this anew for each tab, so its tab never changes.
  const view = untrack(() => {
    tab.vector ??= { mode: 'browse', filter: '', limit: 50, withVectors: false, by: 'vector', query: '', using: '', threshold: '', points: [], next: null, ran: false };
    // ??= returns the plain object, not the reactive copy the tab keeps.
    return tab.vector;
  });

  let info = $state<VectorCollection | null>(null);
  let infoError = $state('');
  let busy = $state(false);
  let error = $state('');
  let selected = $state<Record<string, boolean>>({});
  let open = $state<Record<string, boolean>>({});
  let adding = $state(false);
  let addText = $state('');

  // Named dense vectors, for collections with several; a single unnamed one
  // needs no choice.
  const named = $derived((info?.vectors ?? []).filter((v) => v.name && !v.sparse));
  const dense = $derived((info?.vectors ?? []).filter((v) => !v.sparse));
  const size = $derived(dense.find((v) => v.name === view.using)?.size ?? dense[0]?.size ?? 0);
  const selectedIds = $derived(view.points.filter((p) => selected[key(p.id)]).map((p) => p.id));
  const searching = $derived(view.mode === 'search');

  function key(id: unknown) {
    return typeof id === 'string' ? 's:' + id : 'n:' + String(id);
  }

  function call<T>(fn: () => Promise<T>) {
    return withCredentials(tab.connectionId, fn);
  }

  function parseFilter(): unknown {
    const text = view.filter.trim();
    if (!text) return undefined;
    // Milvus filters are expressions, sent as written.
    if (filterForm.expr) return text;
    let f: unknown;
    try {
      f = JSON.parse(text);
    } catch {
      throw new Error(t('vector.badFilter'));
    }
    if (!f || typeof f !== 'object' || Array.isArray(f)) throw new Error(t('vector.badFilter'));
    return f;
  }

  function parseId(text: string): string | number {
    const s = text.trim();
    return /^\d+$/.test(s) ? Number(s) : s;
  }

  async function loadInfo() {
    infoError = '';
    try {
      info = await call(() => vectorApi.collection(tab.connectionId, name));
      if (!view.using && named.length && dense.every((v) => v.name)) view.using = named[0].name;
    } catch (e) {
      infoError = errorMessage(e);
    }
  }

  async function browse(more = false) {
    error = '';
    busy = true;
    try {
      const filter = parseFilter();
      const res = await call(() =>
        vectorApi.scroll(tab.connectionId, name, { filter, limit: view.limit, offset: more ? view.next : undefined, with_vectors: view.withVectors }),
      );
      view.points = more ? [...view.points, ...res.points] : res.points;
      view.next = res.next ?? null;
      view.count = undefined;
      view.ran = true;
      if (!more) selected = {};
    } catch (e) {
      error = errorMessage(e);
    } finally {
      busy = false;
    }
  }

  async function search(byId?: string | number) {
    error = '';
    if (byId !== undefined) {
      view.mode = 'search';
      view.by = 'id';
      view.query = String(byId);
    }
    busy = true;
    try {
      const filter = parseFilter();
      const body: Parameters<typeof vectorApi.search>[2] = { filter, limit: view.limit, using: view.using || undefined, with_vectors: view.withVectors };
      if (view.threshold.trim()) {
        const n = Number(view.threshold);
        if (Number.isNaN(n)) throw new Error(t('vector.badThreshold'));
        body.score_threshold = n;
      }
      if (view.by === 'id') {
        if (!view.query.trim()) throw new Error(t('vector.needId'));
        // A point's own id keeps its type: "123" may be a text key.
        body.id = byId ?? parseId(view.query);
      } else {
        let v: unknown;
        try {
          v = JSON.parse(view.query);
        } catch {
          throw new Error(t('vector.badVector'));
        }
        if (!Array.isArray(v) || !v.length || v.some((x) => typeof x !== 'number')) throw new Error(t('vector.badVector'));
        if (size && v.length !== size) throw new Error(t('vector.wrongSize', { got: v.length, want: size }));
        body.vector = v as number[];
      }
      const res = await call(() => vectorApi.search(tab.connectionId, name, body));
      view.points = res.points;
      view.next = null;
      view.ran = true;
      selected = {};
    } catch (e) {
      error = errorMessage(e);
    } finally {
      busy = false;
    }
  }

  function runQuery() {
    return searching ? search() : browse();
  }

  async function count() {
    error = '';
    try {
      const filter = parseFilter();
      const res = await call(() => vectorApi.count(tab.connectionId, name, filter));
      view.count = res.count;
    } catch (e) {
      error = errorMessage(e);
    }
  }

  // write runs a change, asking first where the server holds it back for
  // the production confirmation.
  async function write<T>(what: string, fn: (confirm: boolean) => Promise<T>): Promise<T | undefined> {
    try {
      return await call(() => fn(false));
    } catch (e) {
      if (e instanceof ApiError && e.status === 409 && e.data?.confirmation_required) {
        if (!(await confirmAsked(conn?.name ?? '', what, e.data ?? undefined))) return undefined;
        return await call(() => fn(true));
      }
      throw e;
    }
  }

  async function removeSelected() {
    const ids = selectedIds;
    if (!ids.length || !confirm(t('vector.deleteConfirm', { n: ids.length }))) return;
    try {
      const done = await write(`delete ${name} ${JSON.stringify(ids)}`, (c) => vectorApi.remove(tab.connectionId, name, { ids }, c));
      if (!done) return;
      toast(t('vector.deleted', { n: ids.length }), 'success');
      view.points = view.points.filter((p) => !selected[key(p.id)]);
      selected = {};
      void loadInfo();
    } catch (e) {
      toast(errorMessage(e), 'error');
    }
  }

  async function removeMatching() {
    let filter: unknown;
    try {
      filter = parseFilter();
    } catch (e) {
      error = errorMessage(e);
      return;
    }
    if (!filter || !confirm(t('vector.deleteFilterConfirm'))) return;
    try {
      const done = await write(`delete ${name} filter ${JSON.stringify(filter)}`, (c) => vectorApi.remove(tab.connectionId, name, { filter }, c));
      if (!done) return;
      toast(t('vector.deletedMatching'), 'success');
      void loadInfo();
      void browse();
    } catch (e) {
      toast(errorMessage(e), 'error');
    }
  }

  function startAdd() {
    const sample = Array.from({ length: Math.min(size || 4, 8) }, () => 0);
    const vector = named.length && view.using ? { [view.using]: sample } : sample;
    addText = JSON.stringify([{ id: 1, vector, payload: {} }], null, 2);
    adding = true;
  }

  async function add() {
    let points: VectorPoint[];
    try {
      const v = JSON.parse(addText);
      points = Array.isArray(v) ? v : [v];
    } catch {
      toast(t('vector.badPoints'), 'error');
      return;
    }
    try {
      const done = await write(`upsert ${name} ${JSON.stringify(points.map((p) => p.id))}`, (c) => vectorApi.upsert(tab.connectionId, name, points, c));
      if (!done) return;
      toast(t('vector.written', { n: done.written }), 'success');
      adding = false;
      void loadInfo();
      if (!searching) void browse();
    } catch (e) {
      toast(errorMessage(e), 'error');
    }
  }

  function preview(v: unknown): string {
    if (v === undefined || v === null) return '';
    const s = JSON.stringify(v);
    return s.length > 300 ? s.slice(0, 300) + '…' : s;
  }

  function vectorPreview(v: VectorPoint['vector']): string {
    if (!v) return '';
    if (Array.isArray(v)) return `[${v.slice(0, 4).map((x) => (typeof x === 'number' ? +x.toFixed(4) : x)).join(', ')}${v.length > 4 ? ', …' : ''}] · ${v.length}`;
    return Object.keys(v).join(', ');
  }

  onMount(() => {
    void loadInfo();
    if (!view.ran) void browse();
  });
</script>

<div class="flex h-full flex-col">
  <div class="toolbar gap-2 bg-bg px-3">
    <Boxes size={14} class="shrink-0 text-obj-table" />
    <span class="truncate text-sm font-medium">{name}</span>
    {#if info}
      {#if info.status}
        <span class="pill {info.status === 'green' ? 'bg-ok-soft text-ok' : 'bg-warn-soft text-warn'}" title={t('vector.status')}>{info.status}</span>
      {/if}
      {#if info.points !== undefined}<span class="text-xs text-faint tabular-nums">{t('vector.points', { n: info.points.toLocaleString() })}</span>{/if}
      {#each info.vectors ?? [] as v (v.name)}
        <span class="rounded bg-sunken px-1.5 py-px font-mono text-[11px] text-fg-2" title={t('vector.vectorHint')}>
          {v.name || t('vector.default')}{#if v.sparse} · sparse{:else} · {v.size} · {v.distance}{/if}
        </span>
      {/each}
    {/if}
    <div class="flex-1"></div>
    {#if writable}
      <button class="btn h-[26px] text-xs" onclick={startAdd}><Plus size={13} /> {t('vector.add')}</button>
    {/if}
    <button class="icon-btn" onclick={() => { void loadInfo(); void runQuery(); }} title={t('common.refresh')} aria-label={t('common.refresh')}>
      <RefreshCw size={14} class={busy ? 'animate-spin' : ''} />
    </button>
  </div>

  {#if infoError}
    <p class="flex items-start gap-1.5 border-b border-line px-3 py-2 text-xs text-danger"><TriangleAlert size={13} class="mt-0.5 shrink-0" /> {infoError}</p>
  {/if}

  <form class="flex shrink-0 flex-col gap-2 border-b border-line bg-panel px-3 py-2" onsubmit={(e) => { e.preventDefault(); void runQuery(); }}>
    <div class="flex flex-wrap items-center gap-2">
      <div class="flex overflow-hidden rounded-md border border-line text-xs" role="radiogroup" aria-label={t('vector.mode')}>
        {#each [{ m: 'browse' as const, Icon: ListFilter }, { m: 'search' as const, Icon: Search }] as { m, Icon } (m)}
          <button
            type="button"
            role="radio"
            aria-checked={view.mode === m}
            class="flex h-[26px] items-center gap-1 px-2.5 {view.mode === m ? 'bg-accent-soft font-medium text-fg' : 'text-fg-2 hover:bg-hover'}"
            onclick={() => (view.mode = m)}
          >
            <Icon size={12} /> {t(`vector.mode_${m}`)}
          </button>
        {/each}
      </div>

      {#if searching}
        <select class="input h-[26px] w-auto text-xs" bind:value={view.by} aria-label={t('vector.by')}>
          <option value="vector">{t('vector.byVector')}</option>
          <option value="id">{t('vector.byId')}</option>
        </select>
        {#if named.length > 1 || (named.length && dense.every((v) => v.name))}
          <select class="input h-[26px] w-auto text-xs" bind:value={view.using} aria-label={t('vector.using')} title={t('vector.using')}>
            {#each named as v (v.name)}<option value={v.name}>{v.name} · {v.size}</option>{/each}
          </select>
        {/if}
        <label class="flex items-center gap-1.5 text-xs text-fg-2">
          {filterForm.distance ? t('vector.maxDistance') : t('vector.threshold')}
          <input class="input h-[26px] w-20 text-xs" inputmode="decimal" bind:value={view.threshold} placeholder="0.75" />
        </label>
      {/if}

      <label class="flex items-center gap-1.5 text-xs text-fg-2">
        {t('vector.limit')}
        <input class="input h-[26px] w-20 text-xs tabular-nums" type="number" min="1" max="1000" bind:value={view.limit} />
      </label>
      <label class="flex items-center gap-1.5 text-xs text-fg-2"><input type="checkbox" bind:checked={view.withVectors} /> {t('vector.withVectors')}</label>

      <div class="flex-1"></div>
      {#if !searching}
        <button type="button" class="btn h-[26px] text-xs" onclick={count} title={t('vector.countHint')}><Hash size={12} /> {t('vector.count')}</button>
        {#if view.count !== undefined}<span class="text-xs text-fg-2 tabular-nums">{t('vector.matching', { n: view.count.toLocaleString() })}</span>{/if}
      {/if}
      <button class="btn-primary h-[26px] text-xs" disabled={busy}>
        {#if busy}<LoaderCircle size={12} class="animate-spin" />{/if}
        {searching ? t('vector.search') : t('vector.run')}
      </button>
    </div>

    {#if searching}
      {#if view.by === 'id'}
        <input class="input h-[26px] font-mono text-xs" bind:value={view.query} placeholder={t('vector.idPlaceholder')} aria-label={t('vector.byId')} />
      {:else}
        <textarea
          class="input min-h-14 font-mono text-xs"
          bind:value={view.query}
          spellcheck="false"
          placeholder={size ? t('vector.vectorPlaceholder', { n: size }) : '[0.12, -0.03, …]'}
          aria-label={t('vector.byVector')}
        ></textarea>
      {/if}
    {/if}

    <div class="flex items-start gap-2">
      <textarea
        class="input min-h-9 flex-1 font-mono text-xs"
        rows="2"
        bind:value={view.filter}
        spellcheck="false"
        placeholder={filterForm.example}
        aria-label={t('vector.filter')}
        onkeydown={(e) => { if ((e.ctrlKey || e.metaKey) && e.key === 'Enter') { e.preventDefault(); void runQuery(); } }}
      ></textarea>
      {#if info?.payload?.length}
        <div class="flex max-w-[40%] flex-wrap gap-1 pt-1" title={t('vector.indexedHint')}>
          {#each info.payload as f (f.name)}
            <span class="rounded bg-sunken px-1.5 py-px font-mono text-[11px] text-fg-2">{f.name}<span class="text-faint">:{f.type}</span></span>
          {/each}
        </div>
      {/if}
    </div>
  </form>

  {#if error}
    <p class="flex items-start gap-1.5 border-b border-line px-3 py-2 text-xs text-danger"><TriangleAlert size={13} class="mt-0.5 shrink-0" /> {error}</p>
  {/if}

  {#if writable && (selectedIds.length || (!searching && view.filter.trim()))}
    <div class="flex shrink-0 items-center gap-2 border-b border-line bg-bg px-3 py-1.5 text-xs">
      {#if selectedIds.length}
        <span class="text-fg-2">{t('vector.selected', { n: selectedIds.length })}</span>
        <button class="btn h-6 text-xs hover:text-danger" onclick={removeSelected}><Trash2 size={12} /> {t('vector.deleteSelected')}</button>
      {/if}
      {#if !searching && view.filter.trim()}
        <button class="btn h-6 text-xs hover:text-danger" onclick={removeMatching}><Trash2 size={12} /> {t('vector.deleteMatching')}</button>
      {/if}
    </div>
  {/if}

  <div class="min-h-0 flex-1 overflow-auto">
    {#if busy && !view.points.length}
      <p class="flex items-center gap-2 p-4 text-sm text-muted"><LoaderCircle size={14} class="animate-spin" /> {t('common.loading')}</p>
    {:else if view.ran && !view.points.length}
      <p class="p-6 text-center text-sm text-muted">{searching ? t('vector.noResults') : t('vector.empty')}</p>
    {:else if view.points.length}
      <table class="w-full border-collapse text-xs">
        <thead class="sticky top-0 z-10 bg-panel">
          <tr>
            {#if writable}
              <th class="h-7 w-7 border-b border-line px-2">
                <input
                  type="checkbox"
                  aria-label={t('vector.selectAll')}
                  checked={selectedIds.length === view.points.length}
                  onchange={(e) => {
                    const on = (e.target as HTMLInputElement).checked;
                    selected = on ? Object.fromEntries(view.points.map((p) => [key(p.id), true])) : {};
                  }}
                />
              </th>
            {/if}
            <th class="h-7 w-6 border-b border-line"></th>
            <th class="h-7 border-b border-line px-2 text-left font-medium whitespace-nowrap text-fg-2">id</th>
            {#if searching}<th class="h-7 border-b border-line px-2 text-right font-medium text-fg-2">{filterForm.distance ? t('vector.distance') : t('vector.score')}</th>{/if}
            <th class="h-7 w-full border-b border-line px-2 text-left font-medium text-fg-2">payload</th>
            {#if view.withVectors}<th class="h-7 border-b border-line px-2 text-left font-medium text-fg-2">vector</th>{/if}
            <th class="sticky right-0 w-px border-b border-line bg-panel px-2"></th>
          </tr>
        </thead>
        <tbody>
          {#each view.points as p (key(p.id))}
            {@const k = key(p.id)}
            <tr class="group border-b border-line-soft hover:bg-hover {selected[k] ? 'bg-row-active' : ''}">
              {#if writable}
                <td class="h-7 px-2"><input type="checkbox" bind:checked={selected[k]} aria-label={t('vector.select')} /></td>
              {/if}
              <td class="h-7">
                <button class="flex size-6 items-center justify-center text-faint hover:text-fg" onclick={() => (open[k] = !open[k])} aria-label={t('vector.details')} aria-expanded={!!open[k]}>
                  {#if open[k]}<ChevronDown size={13} />{:else}<ChevronRight size={13} />{/if}
                </button>
              </td>
              <td class="h-7 px-2 font-mono whitespace-nowrap text-type-id">{p.id}</td>
              {#if searching}<td class="h-7 px-2 text-right font-mono tabular-nums">{p.score?.toFixed(4)}</td>{/if}
              <td class="h-7 max-w-0 truncate px-2 font-mono text-fg-2" title={preview(p.payload)}>{preview(p.payload)}</td>
              {#if view.withVectors}<td class="h-7 px-2 font-mono whitespace-nowrap text-faint">{vectorPreview(p.vector)}</td>{/if}
              <td class="sticky right-0 bg-bg px-1 whitespace-nowrap group-hover:bg-hover">
                <div class="flex items-center justify-end gap-0.5">
                  <button class="btn h-6 px-1.5 text-xs" onclick={() => search(p.id)} title={t('vector.similarHint')}>{t('vector.similar')}</button>
                  <button class="icon-btn size-6" onclick={() => copyText(String(p.id))} title={t('vector.copyId')} aria-label={t('vector.copyId')}><Copy size={12} /></button>
                </div>
              </td>
            </tr>
            {#if open[k]}
              <tr class="border-b border-line-soft bg-sunken/40">
                <td colspan="7" class="p-0"><JsonTree value={p} depth={2} /></td>
              </tr>
            {/if}
          {/each}
        </tbody>
      </table>
      {#if !searching && view.next !== null && view.next !== undefined}
        <div class="flex justify-center p-3">
          <button class="btn h-7 text-xs" disabled={busy} onclick={() => browse(true)}>
            {#if busy}<LoaderCircle size={12} class="animate-spin" />{/if}
            {t('vector.more')}
          </button>
        </div>
      {/if}
    {/if}
  </div>
</div>

{#if adding}
  <Modal title={t('vector.addTitle', { name })} onclose={() => (adding = false)} width="max-w-2xl">
    <p class="mb-2 text-xs text-muted">{t('vector.addHint')}</p>
    <div class="h-72 overflow-hidden rounded-md border border-line">
      <JsonEditor bind:value={addText} onapply={add} oncancel={() => (adding = false)} />
    </div>
    {#snippet footer()}
      <button class="btn-outline" onclick={() => (adding = false)}>{t('common.cancel')}</button>
      <button class="btn-primary" onclick={add}>{t('vector.write')}</button>
    {/snippet}
  </Modal>
{/if}
