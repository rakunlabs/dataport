<script lang="ts">
  // A collection of a document database such as MongoDB: find documents
  // with a filter, projection and sort, or run an aggregation pipeline.
  // Writable connections also insert, edit, update and delete documents.
  // Documents are Extended JSON, so ObjectIds and dates keep their type
  // through an edit.
  import { onMount, untrack } from 'svelte';
  import { t } from '@/lib/i18n/index.svelte';
  import { ChevronDown, ChevronRight, Code, Copy, FileJson, Hash, ListFilter, LoaderCircle, Pencil, Plus, RefreshCw, Trash2, TriangleAlert, Workflow, Replace } from '@lucide/svelte';
  import Modal from '@/lib/components/ui/Modal.svelte';
  import JsonEditor from '@/lib/components/editor/JsonEditor.svelte';
  import JsonTree from '@/lib/components/result/json/JsonTree.svelte';
  import { ApiError } from '@/lib/api/client';
  import { documentApi } from '@/lib/api/document';
  import type { DocCollection } from '@/lib/api/types';
  import { connection, type Tab } from '@/lib/stores/workspace.svelte';
  import { withCredentials } from '@/lib/stores/credentials.svelte';
  import { confirmAsked } from '@/lib/stores/confirm.svelte';
  import { errorMessage, toast } from '@/lib/stores/toast.svelte';
  import { copyText } from '@/lib/helper/clipboard';
  import { docFeatures } from '@/lib/helper/databases';

  let { tab }: { tab: Tab } = $props();

  type Doc = Record<string, unknown>;

  const conn = $derived(connection(tab.connectionId));
  const writable = $derived(!!conn && !conn.read_only);
  const db = $derived(tab.schema ?? '');
  const name = $derived(tab.table ?? '');
  const ns = $derived(db ? `${db}.${name}` : name);
  const features = $derived(docFeatures(conn?.db_type ?? ''));
  const modes = $derived([
    { m: 'find' as const, Icon: ListFilter },
    ...(features.aggregate ? [{ m: 'aggregate' as const, Icon: Workflow }] : []),
    ...(features.statement ? [{ m: 'statement' as const, Icon: Code }] : []),
  ]);

  // The queries and results live on the tab, so switching tabs keeps them.
  // The workspace mounts this anew for each tab, so its tab never changes.
  const view = untrack(() => {
    tab.document ??= { mode: 'find', filter: '', projection: '', sort: '', pipeline: '[\n  {"$match": {}}\n]', limit: 50, documents: [], next: '', ran: false };
    tab.document.statement ??= `SELECT * FROM "${tab.table}"`;
    // ??= returns the plain object, not the reactive copy the tab keeps.
    return tab.document;
  });

  let info = $state<DocCollection | null>(null);
  let infoError = $state('');
  let busy = $state(false);
  let error = $state('');
  let selected = $state<Record<number, boolean>>({});
  let open = $state<Record<number, boolean>>({});
  // The open editor: insert new documents, replace one, or update matches.
  let editor = $state<{ kind: 'insert' | 'replace' | 'update'; text: string; id?: unknown; many?: boolean } | null>(null);

  const finding = $derived(view.mode === 'find');
  const docs = $derived(view.documents as Doc[]);
  // The attributes that name a document: _id, or a DynamoDB item's primary
  // key, the first index the collection reports.
  const keyNames = $derived(features.byFilter ? ['_id'] : Object.keys(info?.indexes?.[0]?.keys ?? {}));
  // Only documents with their key can be edited or deleted one by one.
  const selectedKeys = $derived(docs.filter((d, i) => selected[i] && keyOf(d)).map((d) => keyOf(d) as Doc));

  // keyOf is the filter that names a document, or undefined without its key.
  function keyOf(d: Doc): Doc | undefined {
    if (!keyNames.length || keyNames.some((k) => d[k] === undefined)) return undefined;
    return Object.fromEntries(keyNames.map((k) => [k, d[k]]));
  }

  function call<T>(fn: () => Promise<T>) {
    return withCredentials(tab.connectionId, fn);
  }

  // parseFilter reads the filter: a JSON object, or on databases that take
  // them, a condition written as text.
  function parseFilter(): Doc | string | undefined {
    const s = view.filter.trim();
    if (!features.byFilter && s && !s.startsWith('{')) return s;
    return parse(s, t('document.filter'));
  }

  // parse reads an optional JSON object of the query form.
  function parse(text: string, label: string): Doc | undefined {
    const s = text.trim();
    if (!s) return undefined;
    let v: unknown;
    try {
      v = JSON.parse(s);
    } catch {
      throw new Error(t('document.badJson', { what: label }));
    }
    if (!v || typeof v !== 'object' || Array.isArray(v)) throw new Error(t('document.badObject', { what: label }));
    return v as Doc;
  }

  function parsePipeline(): unknown[] {
    let v: unknown;
    try {
      v = JSON.parse(view.pipeline);
    } catch {
      throw new Error(t('document.badJson', { what: t('document.pipeline') }));
    }
    if (!Array.isArray(v)) throw new Error(t('document.badPipeline'));
    return v;
  }

  async function loadInfo() {
    infoError = '';
    try {
      info = await call(() => documentApi.collection(tab.connectionId, db, name));
    } catch (e) {
      infoError = errorMessage(e);
    }
  }

  async function find(more = false) {
    error = '';
    busy = true;
    try {
      const body = {
        filter: parseFilter(),
        projection: parse(view.projection, t('document.projection')),
        sort: features.sort ? parse(view.sort, t('document.sort')) : undefined,
        limit: view.limit,
        cursor: more ? view.next : undefined,
      };
      const res = await call(() => documentApi.find(tab.connectionId, db, name, body));
      view.documents = more ? [...view.documents, ...res.documents] : res.documents;
      view.next = res.next;
      if (!more) {
        view.count = undefined;
        selected = {};
        open = {};
      }
      view.ran = true;
    } catch (e) {
      error = errorMessage(e);
    } finally {
      busy = false;
    }
  }

  async function aggregate() {
    error = '';
    busy = true;
    try {
      const pipeline = parsePipeline();
      const res = await write(`aggregate ${ns} ${JSON.stringify(pipeline)}`, (c) => documentApi.aggregate(tab.connectionId, db, name, pipeline, view.limit, c));
      if (!res) return;
      view.documents = res.documents;
      view.next = '';
      view.ran = true;
      selected = {};
      open = {};
    } catch (e) {
      error = errorMessage(e);
    } finally {
      busy = false;
    }
  }

  async function statement(more = false) {
    error = '';
    busy = true;
    try {
      const text = (view.statement ?? '').trim();
      const res = await write(text, (c) => documentApi.statement(tab.connectionId, text, view.limit, more ? view.next : undefined, c));
      if (!res) return;
      if (res.write) {
        toast(t('document.statementDone'), 'success');
        void loadInfo();
      }
      view.documents = more ? [...view.documents, ...res.documents] : res.documents;
      view.next = res.next;
      view.ran = true;
      if (!more) {
        selected = {};
        open = {};
      }
    } catch (e) {
      error = errorMessage(e);
    } finally {
      busy = false;
    }
  }

  function runQuery() {
    return view.mode === 'find' ? find() : view.mode === 'statement' ? statement() : aggregate();
  }

  function more() {
    return view.mode === 'statement' ? statement(true) : find(true);
  }

  async function count() {
    error = '';
    try {
      const filter = parseFilter();
      const res = await call(() => documentApi.count(tab.connectionId, db, name, filter));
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

  // after a change, the counts and the page are read again.
  function changed() {
    void loadInfo();
    if (finding) void find();
  }

  async function removeKeys(keys: Doc[]) {
    if (!keys.length || !confirm(t('document.deleteConfirm', { n: keys.length }))) return;
    try {
      let deleted = 0;
      if (features.byFilter) {
        const filter = { _id: { $in: keys.map((k) => k._id) } };
        const res = await write(`delete ${ns} ${JSON.stringify(filter)}`, (c) => documentApi.remove(tab.connectionId, db, name, filter, true, c));
        if (!res) return;
        deleted = res.deleted;
      } else {
        // Items go one by one by their key; production asks once.
        let confirmed = false;
        for (const key of keys) {
          const res = await write(`delete ${ns} ${JSON.stringify(key)}`, (c) => documentApi.remove(tab.connectionId, db, name, key, false, c || confirmed));
          if (!res) break;
          confirmed = true;
          deleted += res.deleted;
        }
      }
      toast(t('document.deleted', { n: deleted }), 'success');
      changed();
    } catch (e) {
      toast(errorMessage(e), 'error');
    }
  }

  async function removeMatching() {
    let filter: Doc | string | undefined;
    try {
      filter = parseFilter();
    } catch (e) {
      error = errorMessage(e);
      return;
    }
    if (!filter || !confirm(t('document.deleteFilterConfirm'))) return;
    try {
      const res = await write(`delete ${ns} many ${JSON.stringify(filter)}`, (c) => documentApi.remove(tab.connectionId, db, name, filter, true, c));
      if (!res) return;
      toast(t('document.deleted', { n: res.deleted }), 'success');
      changed();
    } catch (e) {
      toast(errorMessage(e), 'error');
    }
  }

  function startInsert() {
    const sample: Doc = {};
    for (const f of info?.fields ?? []) if (f.name !== '_id') sample[f.name] = null;
    editor = { kind: 'insert', text: JSON.stringify([sample], null, 2) };
  }

  function startEdit(d: Doc) {
    editor = { kind: 'replace', text: JSON.stringify(d, null, 2), id: keyOf(d) };
  }

  function startUpdate() {
    editor = { kind: 'update', text: '{\n  "$set": {}\n}', many: true };
  }

  async function save() {
    if (!editor) return;
    const e = editor;
    let v: unknown;
    try {
      v = JSON.parse(e.text);
    } catch {
      toast(t('document.badJson', { what: t('document.document') }), 'error');
      return;
    }
    try {
      if (e.kind === 'insert') {
        const list = Array.isArray(v) ? v : [v];
        const res = await write(`insert ${ns} (${list.length})`, (c) => documentApi.insert(tab.connectionId, db, name, list, c));
        if (!res) return;
        toast(t('document.inserted', { n: res.inserted_ids?.length ?? list.length }), 'success');
      } else if (e.kind === 'replace') {
        const filter = e.id as Doc;
        const res = await write(`replace ${ns} ${JSON.stringify(filter)}`, (c) => documentApi.update(tab.connectionId, db, name, { filter, replace: v }, c));
        if (!res) return;
        toast(res.matched ? t('document.saved') : t('document.gone'), res.matched ? 'success' : 'error');
      } else {
        const filter = parseFilter() ?? {};
        const what = `update ${ns} ${JSON.stringify(filter)} ${JSON.stringify(v)}`;
        const res = await write(what, (c) => documentApi.update(tab.connectionId, db, name, { filter, update: v, many: e.many }, c));
        if (!res) return;
        toast(t('document.updated', { matched: res.matched, modified: res.modified }), 'success');
      }
      editor = null;
      changed();
    } catch (err) {
      toast(errorMessage(err), 'error');
    }
  }

  // keyText shows what names a document: its _id, or its key's values.
  function keyText(d: Doc | undefined): string {
    if (!d) return '';
    if (features.byFilter) return idText(d._id);
    return keyNames.map((k) => idText(d[k])).join(' · ');
  }

  function idText(id: unknown): string {
    if (id === undefined) return '';
    if (id && typeof id === 'object') {
      const o = id as Record<string, unknown>;
      if (typeof o.$oid === 'string') return o.$oid;
      if (typeof o.$uuid === 'string') return o.$uuid;
    }
    return typeof id === 'string' ? id : JSON.stringify(id);
  }

  // preview is a document without its key, on one line.
  function preview(d: Doc): string {
    const rest = Object.fromEntries(Object.entries(d).filter(([k]) => !keyNames.includes(k)));
    const s = JSON.stringify(rest);
    return s.length > 400 ? s.slice(0, 400) + '…' : s;
  }

  function keys(k: Record<string, unknown>): string {
    return Object.entries(k)
      .map(([f, v]) => `${f}:${v}`)
      .join(', ');
  }

  function submitOnCtrlEnter(e: KeyboardEvent) {
    if ((e.ctrlKey || e.metaKey) && e.key === 'Enter') {
      e.preventDefault();
      void runQuery();
    }
  }

  onMount(() => {
    void loadInfo();
    if (!view.ran) void find();
  });
</script>

<div class="flex h-full flex-col">
  <div class="toolbar gap-2 bg-bg px-3">
    <FileJson size={14} class="shrink-0 text-obj-table" />
    <span class="truncate text-sm font-medium" title={ns}>{#if db}<span class="text-muted">{db}.</span>{/if}{name}</span>
    {#if info}
      {#if info.type && info.type !== 'collection'}<span class="pill bg-sunken text-fg-2">{info.type}</span>{/if}
      {#if info.documents !== undefined}<span class="text-xs text-faint tabular-nums" title={t('document.estimated')}>{t('document.documents', { n: info.documents.toLocaleString() })}</span>{/if}
      {#each info.indexes ?? [] as ix (ix.name)}
        <span class="rounded bg-sunken px-1.5 py-px font-mono text-[11px] text-fg-2" title={t('document.index', { name: ix.name })}>
          {keys(ix.keys)}{#if ix.unique} · unique{/if}
        </span>
      {/each}
    {/if}
    <div class="flex-1"></div>
    {#if writable}
      <button class="btn h-[26px] text-xs" onclick={startInsert}><Plus size={13} /> {t('document.insert')}</button>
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
        {#each modes as { m, Icon } (m)}
          <button
            type="button"
            role="radio"
            aria-checked={view.mode === m}
            class="flex h-[26px] items-center gap-1 px-2.5 {view.mode === m ? 'bg-accent-soft font-medium text-fg' : 'text-fg-2 hover:bg-hover'}"
            onclick={() => (view.mode = m)}
          >
            <Icon size={12} /> {t(`document.mode_${m}`)}
          </button>
        {/each}
      </div>

      <label class="flex items-center gap-1.5 text-xs text-fg-2">
        {t('vector.limit')}
        <input class="input h-[26px] w-20 text-xs tabular-nums" type="number" min="1" max="1000" bind:value={view.limit} />
      </label>

      <div class="flex-1"></div>
      {#if finding}
        <button type="button" class="btn h-[26px] text-xs" onclick={count} title={t('document.countHint')}><Hash size={12} /> {t('vector.count')}</button>
        {#if view.count !== undefined}<span class="text-xs text-fg-2 tabular-nums">{t('vector.matching', { n: view.count.toLocaleString() })}</span>{/if}
      {/if}
      <button class="btn-primary h-[26px] text-xs" disabled={busy}>
        {#if busy}<LoaderCircle size={12} class="animate-spin" />{/if}
        {t('vector.run')}
      </button>
    </div>

    {#if finding}
      <div class="flex items-start gap-2">
        <textarea
          class="input min-h-9 flex-1 font-mono text-xs"
          rows="2"
          bind:value={view.filter}
          spellcheck="false"
          placeholder={features.filterExample}
          aria-label={t('document.filter')}
          onkeydown={submitOnCtrlEnter}
        ></textarea>
        {#if info?.fields?.length}
          <div class="flex max-h-16 max-w-[40%] flex-wrap gap-1 overflow-auto pt-1" title={t('document.fieldsHint')}>
            {#each info.fields as f (f.name)}
              <span class="rounded bg-sunken px-1.5 py-px font-mono text-[11px] text-fg-2">{f.name}<span class="text-faint">:{f.types.join('|')}</span></span>
            {/each}
          </div>
        {/if}
      </div>
      <div class="grid grid-cols-2 gap-2">
        <input class="input h-[26px] font-mono text-xs" bind:value={view.projection} spellcheck="false" placeholder={t('document.projectionPlaceholder')} aria-label={t('document.projection')} onkeydown={submitOnCtrlEnter} />
        {#if features.sort}
          <input class="input h-[26px] font-mono text-xs" bind:value={view.sort} spellcheck="false" placeholder={t('document.sortPlaceholder')} aria-label={t('document.sort')} onkeydown={submitOnCtrlEnter} />
        {/if}
      </div>
    {:else if view.mode === 'statement'}
      <textarea
        class="input min-h-24 font-mono text-xs"
        rows="5"
        bind:value={view.statement}
        spellcheck="false"
        aria-label={t('document.statement')}
        title={t('document.statementHint')}
        onkeydown={submitOnCtrlEnter}
      ></textarea>
    {:else}
      <textarea
        class="input min-h-24 font-mono text-xs"
        rows="5"
        bind:value={view.pipeline}
        spellcheck="false"
        aria-label={t('document.pipeline')}
        onkeydown={submitOnCtrlEnter}
      ></textarea>
    {/if}
  </form>

  {#if error}
    <p class="flex items-start gap-1.5 border-b border-line px-3 py-2 text-xs text-danger"><TriangleAlert size={13} class="mt-0.5 shrink-0" /> {error}</p>
  {/if}

  {#if writable && finding && (selectedKeys.length || (features.byFilter && view.filter.trim()))}
    <div class="flex shrink-0 items-center gap-2 border-b border-line bg-bg px-3 py-1.5 text-xs">
      {#if selectedKeys.length}
        <span class="text-fg-2">{t('vector.selected', { n: selectedKeys.length })}</span>
        <button class="btn h-6 text-xs hover:text-danger" onclick={() => removeKeys(selectedKeys)}><Trash2 size={12} /> {t('vector.deleteSelected')}</button>
      {/if}
      {#if features.byFilter && view.filter.trim()}
        <button class="btn h-6 text-xs" onclick={startUpdate}><Replace size={12} /> {t('document.updateMatching')}</button>
        <button class="btn h-6 text-xs hover:text-danger" onclick={removeMatching}><Trash2 size={12} /> {t('vector.deleteMatching')}</button>
      {/if}
    </div>
  {/if}

  <div class="min-h-0 flex-1 overflow-auto">
    {#if busy && !docs.length}
      <p class="flex items-center gap-2 p-4 text-sm text-muted"><LoaderCircle size={14} class="animate-spin" /> {t('common.loading')}</p>
    {:else if view.ran && !docs.length}
      <p class="p-6 text-center text-sm text-muted">{t('document.empty')}</p>
    {:else if docs.length}
      <table class="w-full border-collapse text-xs">
        <thead class="sticky top-0 z-10 bg-panel">
          <tr>
            {#if writable && finding}
              <th class="h-7 w-7 border-b border-line px-2">
                <input
                  type="checkbox"
                  aria-label={t('vector.selectAll')}
                  checked={selectedKeys.length > 0 && selectedKeys.length === docs.filter((d) => keyOf(d)).length}
                  onchange={(e) => {
                    const on = (e.target as HTMLInputElement).checked;
                    selected = on ? Object.fromEntries(docs.map((_, i) => [i, true])) : {};
                  }}
                />
              </th>
            {/if}
            <th class="h-7 w-6 border-b border-line"></th>
            <th class="h-7 border-b border-line px-2 text-left font-medium whitespace-nowrap text-fg-2">{keyNames.join(' · ') || t('document.key')}</th>
            <th class="h-7 w-full border-b border-line px-2 text-left font-medium text-fg-2">{t('document.document')}</th>
            <th class="sticky right-0 w-px border-b border-line bg-panel px-2"></th>
          </tr>
        </thead>
        <tbody>
          {#each docs as d, i (i)}
            <tr class="group border-b border-line-soft hover:bg-hover {selected[i] ? 'bg-row-active' : ''}">
              {#if writable && finding}
                <td class="h-7 px-2"><input type="checkbox" bind:checked={selected[i]} disabled={!keyOf(d)} aria-label={t('vector.select')} /></td>
              {/if}
              <td class="h-7">
                <button class="flex size-6 items-center justify-center text-faint hover:text-fg" onclick={() => (open[i] = !open[i])} aria-label={t('vector.details')} aria-expanded={!!open[i]}>
                  {#if open[i]}<ChevronDown size={13} />{:else}<ChevronRight size={13} />{/if}
                </button>
              </td>
              <td class="h-7 px-2 font-mono whitespace-nowrap text-type-id">{keyText(keyOf(d))}</td>
              <td class="h-7 max-w-0 truncate px-2 font-mono text-fg-2" title={preview(d)}>{preview(d)}</td>
              <td class="sticky right-0 bg-bg px-1 whitespace-nowrap group-hover:bg-hover">
                <div class="flex items-center justify-end gap-0.5">
                  {#if writable && finding && keyOf(d)}
                    <button class="icon-btn size-6" onclick={() => startEdit(d)} title={t('common.edit')} aria-label={t('common.edit')}><Pencil size={12} /></button>
                    <button class="icon-btn size-6 hover:text-danger" onclick={() => removeKeys([keyOf(d) as Doc])} title={t('common.delete')} aria-label={t('common.delete')}><Trash2 size={12} /></button>
                  {/if}
                  <button class="icon-btn size-6" onclick={() => copyText(JSON.stringify(d, null, 2))} title={t('document.copy')} aria-label={t('document.copy')}><Copy size={12} /></button>
                </div>
              </td>
            </tr>
            {#if open[i]}
              <tr class="border-b border-line-soft bg-sunken/40">
                <td colspan="5" class="p-0"><JsonTree value={d} depth={2} /></td>
              </tr>
            {/if}
          {/each}
        </tbody>
      </table>
      {#if view.mode !== 'aggregate' && view.next}
        <div class="flex justify-center p-3">
          <button class="btn h-7 text-xs" disabled={busy} onclick={more}>
            {#if busy}<LoaderCircle size={12} class="animate-spin" />{/if}
            {t('vector.more')}
          </button>
        </div>
      {/if}
    {/if}
  </div>
</div>

{#if editor}
  {@const e = editor}
  <Modal
    title={e.kind === 'insert' ? t('document.insertTitle', { name: ns }) : e.kind === 'replace' ? t('document.editTitle', { id: keyText(e.id as Doc) }) : t('document.updateTitle', { name: ns })}
    onclose={() => (editor = null)}
    width="max-w-2xl"
  >
    <p class="mb-2 text-xs text-muted">
      {e.kind === 'insert' ? (features.byFilter ? t('document.insertHint') : t('document.insertHintDynamo')) : e.kind === 'replace' ? t('document.editHint') : t('document.updateHint', { filter: view.filter.trim() })}
    </p>
    <div class="h-72 overflow-hidden rounded-md border border-line">
      <JsonEditor bind:value={editor.text} onapply={save} oncancel={() => (editor = null)} />
    </div>
    {#if e.kind === 'update'}
      <label class="mt-2 flex items-center gap-1.5 text-xs text-fg-2"><input type="checkbox" bind:checked={editor.many} /> {t('document.updateMany')}</label>
    {/if}
    {#snippet footer()}
      <button class="btn-outline" onclick={() => (editor = null)}>{t('common.cancel')}</button>
      <button class="btn-primary" onclick={save}>{t('vector.write')}</button>
    {/snippet}
  </Modal>
{/if}
