<script lang="ts" module>
  // Tabs whose notebook was read from the server since the page loaded; a
  // restored, unchanged notebook is read again once.
  const fresh = new Set<string>();
</script>

<script lang="ts">
  import { onMount } from 'svelte';
  import { ArrowRightLeft, CloudDownload, CloudUpload, Code, GitCompare, ShieldCheck, FileCode, LayoutTemplate, Plus, Play, Save, Trash2, RefreshCw, Square, Download, Info, LoaderCircle, X } from '@lucide/svelte';
  import { ApiError } from '@/lib/api/client';
  import * as nb from '@/lib/api/notebooks';
  import { cellType, newCell, setCellType, templateCells, type NotebookQuestion, type NotebookTemplate, type NotebookCell, type NotebookCellType, type NotebookResult } from '@/lib/api/notebooks';
  import { connection, persist, closeTab, httpConnections, notebookConnections, ws, type Tab } from '@/lib/stores/workspace.svelte';
  import { t } from '@/lib/i18n/index.svelte';
  import { session } from '@/lib/stores/session.svelte';
  import { toast, errorMessage } from '@/lib/stores/toast.svelte';
  import { download, formatDuration } from '@/lib/helper/format';
  import { copyText } from '@/lib/helper/clipboard';
  import TreeMenu, { type MenuItem } from '@/lib/components/workspace/TreeMenu.svelte';
  import Modal from '@/lib/components/ui/Modal.svelte';
  import NotebookCellEditor from '@/lib/components/notebook/NotebookCellEditor.svelte';
  import NotebookCellOutput from '@/lib/components/notebook/NotebookCellOutput.svelte';
  import NotebookRunList from '@/lib/components/notebook/NotebookRunList.svelte';
  import NotebookState from '@/lib/components/notebook/NotebookState.svelte';
  import NotebookSharing from '@/lib/components/notebook/NotebookSharing.svelte';

  let { tab }: { tab: Tab } = $props();
  const note = $derived(tab.notebook);
  const editable = $derived(note?.permission === 'owner' || note?.permission === 'edit');
  const owner = $derived(note?.permission === 'owner');
  const runnable = $derived(note?.permission !== 'view' && !!note);
  let section = $state('cells');
  let loading = $state(false);
  let busy = $state(false);
  let error = $state('');
  const dataText = $derived(tab.notebookInput || '{}');
  let preview = $state<NotebookResult | null>(null);
  let pending = $state<{ cell: string; background: boolean } | null>(null);
  let runsView = $state<NotebookRunList>();
  const endpoint = $derived(new URL(`./api/v1/run/${note?.path || ''}`, location.href.split('#')[0]).href);
  const shellQuote = (v: string) => `'${v.replaceAll("'", "'\\''")}'`;
  // QUERY sends the input in the body and never writes; POST may write.
  let curlMethod = $state<'POST' | 'QUERY'>('POST');
  const curl = $derived(`curl -X ${curlMethod} ${shellQuote(endpoint)} \\\n  -H 'Authorization: Bearer YOUR_TOKEN' \\\n  -H 'Content-Type: application/json' \\\n  --data ${shellQuote(dataText)}`);

  function changed() { tab.dirty = true; if (note) tab.title = note.name || t('notebook.untitled'); persist(); }
  async function load() {
    if (!tab.savedId) {
      if (!tab.notebook) tab.notebook = { id: '', owner_id: '', name: t('notebook.untitled'), path: `notebook-${Date.now()}`, document: { cells: [newCell(tab.connectionId || notebookConnections()[0]?.id, 1, tab.sql)], parameters: [] }, version: 0, published_version: 0, permission: 'owner', created_at: 0, updated_at: 0 };
      changed(); return;
    }
    loading = true; error = '';
    try { tab.notebook = await nb.getNotebook(tab.savedId); tab.title = tab.notebook.name; tab.dirty = false; fresh.add(tab.id); persist(); }
    catch (e) { error = errorMessage(e); } finally { loading = false; }
  }
  onMount(() => { if (!tab.notebook || (tab.savedId && !tab.dirty && !fresh.has(tab.id))) void load(); });
  // Each cell shows the output of the last run under it.
  const outputs = $derived(new Map((tab.notebookResult?.cells ?? []).map((c) => [c.path, c])));
  function clearOutput(path: string) {
    const r = tab.notebookResult; if (!r) return;
    const cells = r.cells.filter((c) => c.path !== path);
    tab.notebookResult = cells.length ? { ...r, cells } : undefined;
  }

  async function save() {
    if (!note || !editable || busy || tab.running) return;
    busy = true; error = '';
    try {
      const content = () => JSON.stringify({ name: tab.notebook?.name, path: tab.notebook?.path, document: tab.notebook?.document });
      const submitted = content();
      const body: nb.NotebookContent = JSON.parse(submitted);
      const keep = trusts;
      const saved = note.id ? await nb.updateNotebook(note.id, { ...body, version: note.version }) : await nb.createNotebook(body);
      if (content() === submitted) { tab.notebook = saved; tab.dirty = false; }
      else if (tab.notebook) {
        // An editor update queued immediately after the request must not be
        // replaced by the acknowledgement of an older document snapshot.
        Object.assign(tab.notebook, { id: saved.id, version: saved.version, permission: saved.permission, owner_id: saved.owner_id, published_version: saved.published_version, created_at: saved.created_at, updated_at: saved.updated_at });
        tab.dirty = true;
      }
      if (keep) trust(saved.version);
      tab.savedId = saved.id; fresh.add(tab.id); tab.title = tab.notebook?.name || saved.name; persist(); toast(t('notebook.saved'), 'success');
    } catch (e) { error = errorMessage(e); } finally { busy = false; }
  }
  // Adding a cell asks for its type first; the types that take rows start
  // with the cell above.
  let addMenu = $state<{ x: number; y: number } | null>(null);
  function openAdd(e: MouseEvent) {
    // The menu closes on any click of the window, this one too.
    e.stopPropagation();
    const r = (e.currentTarget as HTMLElement).getBoundingClientRect();
    addMenu = { x: r.left, y: r.bottom + 4 };
  }
  const addItems = $derived.by((): MenuItem[] => {
    const noApi = !httpConnections().length;
    return [
      { label: 'SQL', icon: Code, action: () => addCell('sql') },
      { label: t('notebook.transfer'), icon: ArrowRightLeft, action: () => addCell('transfer') },
      { sep: true },
      { label: t('notebook.httpSource'), icon: CloudDownload, disabled: noApi, action: () => addCell('request') },
      { label: t('notebook.httpSink'), icon: CloudUpload, disabled: noApi, action: () => addCell('sink') },
      { sep: true },
      { label: t('notebook.compare'), icon: GitCompare, action: () => addCell('compare') },
      { label: t('notebook.check'), icon: ShieldCheck, action: () => addCell('check') },
      { label: t('notebook.program'), icon: FileCode, hidden: !session.user?.notebook_programs, action: () => addCell('program') },
      { sep: true },
      { label: t('notebook.templateLoad'), icon: LayoutTemplate, disabled: noApi, action: () => addTemplate('load') },
      { label: t('notebook.templateBatches'), icon: LayoutTemplate, disabled: noApi, hidden: !session.user?.notebook_programs, action: () => addTemplate('batches') },
      { label: t('notebook.templateTable'), icon: LayoutTemplate, hidden: !session.user?.notebook_programs, action: () => addTemplate('table') },
      { label: t('notebook.templateSync'), icon: LayoutTemplate, disabled: noApi, action: () => addTemplate('sync') },
    ];
  });
  function addTemplate(template: NotebookTemplate) {
    if (!note) return;
    const doc = note.document;
    // The cell a new notebook starts with makes room.
    if (doc.cells.length === 1 && cellType(doc.cells[0]) === 'sql' && doc.cells[0].sql.trim() === 'SELECT 1;') doc.cells = [];
    doc.cells.push(...templateCells(doc, template, notebookConnections()[0]?.id, httpConnections().find((c) => !c.read_only)?.id));
    if (template === 'load' && !doc.parameters.some((p) => p.name === 'dry_run')) doc.parameters.push({ name: 'dry_run', type: 'boolean', required: false, default: true });
    changed();
  }

  // A program asks for a production write while it runs.
  let question = $state<NotebookQuestion | null>(null);
  let answered = '';
  $effect(() => {
    const id = note?.id;
    if (!id || !tab.running || !note?.document.cells.some((c) => c.program)) {
      question = null;
      return;
    }
    let stopped = false;
    let timer: ReturnType<typeof setTimeout>;
    const poll = async () => {
      try {
        const q = await nb.getNotebookQuestion(id);
        if (!stopped) question = q && q.key !== answered ? q : null;
      } catch {
        // The run goes on; the next look may succeed.
      }
      if (!stopped) timer = setTimeout(poll, 700);
    };
    timer = setTimeout(poll, 700);
    return () => {
      stopped = true;
      clearTimeout(timer);
    };
  });
  async function answer(allow: boolean, all = false) {
    const q = question;
    if (!q || !note) return;
    answered = q.key;
    question = null;
    try { await nb.answerNotebookQuestion(note.id, q, allow, all); } catch (e) { answered = ''; error = errorMessage(e); }
  }
  function addCell(type: NotebookCellType) {
    if (!note) return;
    let i = note.document.cells.length + 1; while (note.document.cells.some((c) => c.path === `cell${i}`)) i++;
    const cell = newCell(notebookConnections()[0]?.id, i);
    setCellType(cell, type, httpConnections().find((c) => !c.read_only)?.id);
    const before = note.document.cells.findLast((c) => !c.write)?.path ?? '';
    if (cell.sink && before) cell.sink.from = before;
    if (cell.compare) cell.compare.left = before;
    if (cell.check) cell.check.from = before;
    if (cell.program && before) cell.dependencies = [before];
    if (cell.request || cell.compare || cell.check || cell.program || cell.sink?.from) {
      cell.sql = '';
      cell.connection_id = cell.request ? (httpConnections()[0]?.id ?? '') : '';
    }
    note.document.cells.push(cell); changed();
  }
  function move(i: number, by: number) {
    if (!note) return; const cells = note.document.cells; [cells[i], cells[i + by]] = [cells[i + by], cells[i]]; changed();
  }
  function duplicate(c: NotebookCell) {
    if (!note) return; let path = `${c.path}_copy`; while (note.document.cells.some((x) => x.path === path)) path += '_copy';
    note.document.cells.push({ ...JSON.parse(JSON.stringify(c)), id: crypto.randomUUID(), path }); changed();
  }
  function remove(c: NotebookCell) { if (note && confirm(t('notebook.deleteCell'))) { note.document.cells = note.document.cells.filter((x) => x.id !== c.id); changed(); } }
  function inputData() {
    const v = JSON.parse(dataText);
    if (!v || typeof v !== 'object' || Array.isArray(v)) throw new Error(t('notebook.invalidObject'));
    return v;
  }
  // The user may turn the questions off for a notebook. It is remembered for
  // the version they saw and their own saves after it; a version someone else
  // saved asks again.
  let unasked = $state(false);
  let trusted = $state(0);
  const trustKey = $derived(`dataport.notebook.unasked.${session.user?.id}.${note?.id}`);
  $effect(() => { trusted = Number(localStorage.getItem(trustKey)) || 0; });
  const trusts = $derived(!!note?.id && trusted === note.version);
  function trust(version: number) {
    trusted = version;
    if (version) localStorage.setItem(trustKey, String(version));
    else localStorage.removeItem(trustKey);
  }
  // What the notebook would ask about, or send by email.
  const reach = $derived(note?.document.cells.filter((c) => c.enabled) ?? []);
  const askedWrites = $derived(
    reach.flatMap((c) => {
      if (c.transfer) {
        const to = connection(c.transfer.connection_id);
        return c.transfer.wipe || to?.production ? [{ path: c.path, to: `${to?.name ?? '—'} / ${c.transfer.table}${c.transfer.wipe ? ` · ${t('notebook.wipe')}` : ''}` }] : [];
      }
      const target = connection(c.sink ? c.sink.connection_id : c.connection_id);
      if (!c.write || c.program || !target) return [];
      const changes = !c.sink && /update|delete/i.test(c.sql);
      return target.production || changes ? [{ path: c.path, to: target.name + (changes ? ' · UPDATE / DELETE' : '') }] : [];
    }),
  );
  async function requestRun(cell: string, background: boolean, confirmations: Record<string, string> = {}, isPreview = false, allow = false) {
    if (!note) return;
    const body = { version: note.version, cell, background, data: inputData(), preview: isPreview, confirmations, allow_writes: allow };
    tab.notebookAbort = new AbortController();
    try { return await nb.runNotebook(note.id, body, tab.notebookAbort.signal); }
    catch (e) {
      if (e instanceof ApiError && Array.isArray(e.data?.cells)) {
        const out = e.data as unknown as NotebookResult; tab.notebookResult = out; throw new Error(out.error || errorMessage(e));
      } throw e;
    }
  }
  async function run(cell = '', background = false, previewOnly = false) {
    if (!note?.id || tab.dirty) { error = t('notebook.saveFirst'); return; }
    if (busy || tab.running) return;
    const allow = trusts;
    busy = true; tab.running = true; error = '';
    try {
      // A read-only preview executes dependencies, but no write cells. We
      // never automatically replay a partially committed failed notebook.
      // A write that may change every row (UPDATE or DELETE without WHERE)
      // asks first on any connection too; the preview tells which cells
      // need it, so no cell runs before the user has seen them.
      // A transfer that empties its target first asks too.
      const prodWrite = !allow && note.document.cells.some(
        (c) => c.enabled && (!c.manual || c.path === cell) && ((c.write && !c.transfer && !c.sink && (connection(c.connection_id)?.production || /update|delete/i.test(c.sql))) || !!c.transfer?.wipe || (!!c.transfer && !!connection(c.transfer.connection_id)?.production) || (!!c.sink && !!connection(c.sink.connection_id)?.production)),
      );
      if (previewOnly || prodWrite) {
        const out = await requestRun(cell, false, {}, true) as NotebookResult;
        tab.notebookResult = out;
        if (prodWrite && !previewOnly) {
          if (out.cells.some((c) => c.confirmation && c.needs_confirmation && !c.called_by)) { preview = { ...out, cells: out.cells.filter((c) => c.needs_confirmation && !c.called_by) }; pending = { cell, background }; return; }
          await doRun(cell, background);
        }
      } else await doRun(cell, background, {}, allow);
    } catch (e) { fail(e); } finally { busy = false; tab.running = false; }
  }
  function fail(e: unknown) {
    if (tab.notebookAbort?.signal.aborted) toast(t('notebook.cancelled'), 'info');
    else error = errorMessage(e);
  }
  async function doRun(cell: string, background: boolean, confirmations: Record<string, string> = {}, allow = false) {
    // A cell held back for confirmation after others ran is shown as failed:
    // running again would repeat the writes already committed.
    const out = await requestRun(cell, background, confirmations, false, allow);
    if (!out) return;
    if (background) { toast(t('notebook.backgroundStarted'), 'info', 5000); if (section === 'runs') await runsView?.loadRuns(); else section = 'runs'; }
    else tab.notebookResult = out as NotebookResult;
  }
  async function confirmRun() {
    if (!preview || !pending) return;
    const confirmations: Record<string, string> = {};
    for (const c of preview.cells) if (c.confirmation) confirmations[c.path] = c.confirmation;
    const p = pending; preview = null; pending = null; busy = true; tab.running = true;
    try { await doRun(p.cell, p.background, confirmations); } catch (e) { fail(e); } finally { busy = false; tab.running = false; }
  }
  async function publish(value: boolean) {
    if (!note || tab.dirty) { error = t('notebook.saveFirst'); return; }
    busy = true; error = '';
    try { tab.notebook = await nb.publishNotebook(note.id, note.version, value); persist(); }
    catch (e) { error = errorMessage(e); } finally { busy = false; }
  }
  async function deleteNote() {
    if (!note?.id || !confirm(t('notebook.deleteConfirm'))) return;
    try { await nb.deleteNotebook(note.id); tab.dirty = false; closeTab(tab.id); } catch (e) { error = errorMessage(e); }
  }
  function exportNote() {
    if (!note) return;
    download(`${note.path}.json`, JSON.stringify({ name: note.name, path: note.path, document: note.document }, null, 2), 'application/json');
  }
</script>

<svelte:window onkeydown={(e) => { if ((e.ctrlKey || e.metaKey) && e.key === 's') { e.preventDefault(); void save(); } }} />

<div class="flex h-full min-w-0 flex-col">
  {#if loading}<p class="p-4 text-sm text-muted">{t('common.loading')}</p>{/if}
  {#if error}<div class="flex shrink-0 items-center gap-2 border-b border-danger/30 bg-danger-soft px-3 py-2 text-sm text-danger" role="alert"><span class="flex-1">{error}</span><button class="btn" onclick={() => error = ''}>{t('common.close')}</button></div>{/if}
  {#if note}
    <div class="toolbar overflow-x-auto">
      <input class="input min-w-40 flex-1" bind:value={note.name} oninput={changed} disabled={!editable || busy} aria-label={t('notebook.name')} />
      <span class="whitespace-nowrap text-xs text-muted">{tab.dirty ? t('notebook.unsaved') : t('notebook.savedVersion') + ` ${note.version}`}</span>
      <button class="btn" onclick={exportNote} title={t('notebook.export')} aria-label={t('notebook.export')}><Download size={14} /></button>
      <button class="btn" disabled={!note.id || busy} onclick={() => { if (!tab.dirty || confirm(t('notebook.reloadConfirm'))) void load(); }} title={t('notebook.reload')} aria-label={t('notebook.reload')}><RefreshCw size={14} /></button>
      <button class="btn-primary" onclick={save} disabled={!editable || busy || !tab.dirty}><Save size={14} />{t('common.save')}</button>
    </div>
    <div class="toolbar overflow-x-auto">
      {#each ['cells', 'parameters', 'endpoint', 'runs', ...(owner && note.id && !session.user?.notebooks_shared ? ['sharing'] : [])] as s}
        <button class="btn whitespace-nowrap" class:bg-active={section === s} aria-pressed={section === s} onclick={() => (section = s)}>{t(`notebook.${s}`)}</button>
      {/each}
    </div>
    <div class="min-h-0 flex-1 {section === 'runs' ? 'overflow-hidden' : 'overflow-auto'}">
      {#if section === 'cells'}
        <div class="toolbar sticky top-0 z-10 overflow-x-auto">
          <button class="btn" disabled={!runnable || busy || tab.running || tab.dirty} onclick={() => run()}><Play size={13} />{t('notebook.run')}</button>
          <button class="btn" disabled={!runnable || busy || tab.running || tab.dirty} onclick={() => run('', true)}>{t('notebook.background')}</button>
          <button class="btn" disabled={!runnable || busy || tab.running || tab.dirty} onclick={() => run('', false, true)}>{t('notebook.preview')}</button>
          {#if askedWrites.length}<button class="btn whitespace-nowrap {trusts ? 'bg-active text-warn' : ''}" aria-pressed={trusts} disabled={!runnable || busy || tab.running || tab.dirty} onclick={() => (trusts ? trust(0) : (unasked = true))}>{t('notebook.unasked')}</button>{/if}
          {#if tab.running}<button class="btn text-danger" onclick={() => tab.notebookAbort?.abort()}><Square size={12} />{t('notebook.cancel')}</button>{/if}
          <span class="flex shrink-0 cursor-help text-faint" title={t('notebook.partial')}><Info size={13} /></span>
          <div class="flex-1"></div>
          {#if busy}
            <span class="flex shrink-0 items-center gap-1.5 text-xs text-muted" role="status"><LoaderCircle size={12} class="animate-spin" />{t('notebook.running')}</span>
          {:else if tab.notebookResult}
            <span class="flex shrink-0 items-center gap-1.5 text-xs {tab.notebookResult.error ? 'text-danger' : 'text-muted'}" title={tab.notebookResult.error}>
              {t(`notebook.${tab.notebookResult.status === 'preview' ? 'previewStatus' : tab.notebookResult.status}`)}
              <span class="font-mono text-faint tabular-nums">{formatDuration(tab.notebookResult.duration_ms)}</span>
            </span>
            <button class="icon-btn size-6" onclick={() => (tab.notebookResult = undefined)} title={t('notebook.clearOutputs')} aria-label={t('notebook.clearOutputs')}><X size={13} /></button>
          {/if}
          <div class="toolbar-sep"></div>
          <button class="btn" onclick={openAdd} aria-haspopup="menu" disabled={!editable || busy}><Plus size={14} />{t('notebook.addCell')}</button>
        </div>
        <div class="min-w-0">
          {#each note.document.cells as cell, i (cell.id)}
            <NotebookCellEditor {tab} bind:cell={note.document.cells[i]} {i} last={i === note.document.cells.length - 1} {editable} {runnable} {busy} {changed} run={(path) => run(path)} {save} {move} {duplicate} {remove} />
            {@const out = outputs.get(cell.path)}
            {#if out && cell.enabled}<NotebookCellOutput {tab} {cell} {out} onclear={() => clearOutput(cell.path)} />{/if}
          {/each}
        </div>
        {#if editable}
          <div class="flex justify-center p-3"><button class="btn-outline" onclick={openAdd} aria-haspopup="menu" disabled={busy}><Plus size={14} />{t('notebook.addCell')}</button></div>
        {/if}
      {:else if section === 'parameters'}
        <div class="max-w-4xl space-y-4 p-4">
          <p class="text-xs text-muted">{t('notebook.paramHint')}</p>
          <fieldset disabled={!editable || busy} class="space-y-3">
            {#each note.document.parameters as p, i}
              <div class="flex flex-wrap items-end gap-2">
                <label class="flex flex-col gap-1 text-xs">{t('notebook.name')}<input class="input w-36 font-mono" bind:value={p.name} oninput={changed} /></label>
                <label class="flex flex-col gap-1 text-xs">{t('notebook.type')}<select class="input" bind:value={p.type} onchange={changed}>{#each ['string', 'number', 'boolean', 'json'] as type}<option>{type}</option>{/each}</select></label>
                <label class="flex flex-col gap-1 text-xs">{t('notebook.defaultValue')}<input class="input w-64 font-mono" value={p.default === undefined ? '' : JSON.stringify(p.default)} onchange={(e) => { try { p.default = e.currentTarget.value.trim() ? JSON.parse(e.currentTarget.value) : undefined; changed(); error = ''; } catch { error = t('notebook.invalidJSON'); } }} /></label>
                <label class="flex h-7 items-center gap-1.5 text-xs"><input type="checkbox" bind:checked={p.required} onchange={changed} />{t('notebook.required')}</label>
                <button class="icon-btn" onclick={() => { note.document.parameters.splice(i, 1); changed(); }} title={t('common.delete')} aria-label={t('common.delete')}><Trash2 size={13} /></button>
              </div>
            {/each}
            <button class="btn" onclick={() => { note.document.parameters.push({ name: `param${note.document.parameters.length + 1}`, type: 'string', required: false }); changed(); }}><Plus size={13} />{t('notebook.addParameter')}</button>
          </fieldset>
          <label class="flex flex-col gap-2 text-xs">{t('notebook.inputData')}<textarea class="input h-48 w-full p-2 font-mono" value={dataText} oninput={(e) => { tab.notebookInput = e.currentTarget.value; persist(); }} spellcheck="false"></textarea></label>
          {#if editable && note.id && note.document.cells.some((c) => c.program?.code.includes('state'))}<NotebookState id={note.id} />{/if}
        </div>
      {:else if section === 'endpoint'}
        <div class="max-w-4xl space-y-4 p-4 text-sm">
          <label class="flex max-w-md flex-col gap-1 text-xs">{t('notebook.path')}<input class="input font-mono" bind:value={note.path} oninput={changed} disabled={!editable || busy || note.published_version > 0} /></label>
          <p class="text-xs text-muted">{t('notebook.publishHint')}</p>
          <div class="flex flex-wrap items-center gap-2"><span class="chip">{t('notebook.draft', { version: note.version })}</span>{#if note.published_version}<span class="chip">{t('notebook.published', { version: note.published_version })}</span>{/if}
            {#if owner}<button class="btn-primary" disabled={!note.id || tab.dirty || busy} onclick={() => publish(true)}>{t('notebook.publish')}</button><button class="btn" disabled={!note.published_version || busy} onclick={() => publish(false)}>{t('notebook.unpublish')}</button>{/if}
          </div>
          <p class="text-xs text-muted">{t('notebook.endpointHint')}</p><p class="text-xs text-muted">{t('notebook.tokenHint')}</p>
          <code class="block overflow-x-auto border border-line bg-panel p-3 font-mono text-xs">POST | QUERY {endpoint}<br />POST | QUERY {endpoint}/&lt;cell-path&gt;<br />GET {endpoint}?param=value</code>
          <p class="text-xs text-muted">{t('notebook.methodsHint')}</p>
          <div class="segmented" role="group" aria-label={t('notebook.method')}>
            {#each ['POST', 'QUERY'] as const as m}<button type="button" aria-pressed={curlMethod === m} onclick={() => (curlMethod = m)}>{m}</button>{/each}
          </div>
          <pre class="overflow-auto border border-line bg-panel p-3 font-mono text-xs">{curl}</pre><button class="btn" onclick={() => copyText(curl, t('notebook.copied'))}>{t('notebook.copy')}</button>
          {#if owner && note.id}<div class="border-t border-line pt-4"><button class="btn text-danger" disabled={busy} onclick={deleteNote}><Trash2 size={13} />{t('common.delete')}</button></div>{/if}
        </div>
      {:else if section === 'runs'}
        <NotebookRunList bind:this={runsView} notebook={note.id} canCancel={runnable} />
      {:else if section === 'sharing' && owner && !session.user?.notebooks_shared}
        <NotebookSharing {note} onerror={(msg) => (error = msg)} />
      {/if}
    </div>
  {/if}
</div>

{#if addMenu}<TreeMenu x={addMenu.x} y={addMenu.y} items={addItems} onclose={() => (addMenu = null)} />{/if}

{#if unasked}
  <Modal title={t('notebook.unasked')} width="max-w-xl" onclose={() => (unasked = false)}>
    <p class="mb-3 text-sm">{t('notebook.unaskedHint')}</p>
    <ul class="max-h-[40vh] space-y-1 overflow-auto border border-line bg-panel p-3 font-mono text-xs">
      {#each askedWrites as w}<li>{w.path} → {w.to}</li>{/each}
      {#each reach.filter((c) => c.program?.email) as c}<li>{c.path} → {t('notebook.emailStep')}</li>{/each}
    </ul>
    <p class="mt-3 text-xs text-muted">{t('notebook.unaskedStill')}</p>
    {#snippet footer()}<button class="btn" onclick={() => (unasked = false)}>{t('common.cancel')}</button><button class="btn-danger" onclick={() => { unasked = false; trust(note?.version ?? 0); }}>{t('notebook.unaskedOn')}</button>{/snippet}
  </Modal>
{/if}

{#if question}
  {@const q = question}
  <Modal title={t('notebook.askTitle', { cell: q.cell })} width="max-w-3xl" onclose={() => answer(false)}>
    <p class="mb-3 text-xs text-muted">{t('notebook.askHint', { connection: q.connection })}</p>
    <pre class="max-h-[50vh] overflow-auto border border-line bg-panel p-3 font-mono text-xs">{q.sql}{q.args?.length ? '\n' + JSON.stringify(q.args, null, 2) : ''}</pre>
    {#snippet footer()}<button class="btn" onclick={() => answer(false)}>{t('notebook.askStop')}</button>{#if q.cell !== '@email'}<button class="btn-outline" title={t('notebook.askAllHint')} onclick={() => answer(true, true)}>{t('notebook.askAll')}</button>{/if}<button class="btn-danger" onclick={() => answer(true)}>{t('notebook.askAllow')}</button>{/snippet}
  </Modal>
{/if}

{#if preview}
  <Modal title={t('notebook.confirmWrites')} width="max-w-3xl" onclose={() => { preview = null; pending = null; }}>
    <p class="mb-3 text-xs text-muted">{t('notebook.confirmHint')}</p>
    {#each preview.cells.filter((c) => c.confirmation) as c}<h3 class="mt-3 font-mono text-sm">{c.path}</h3><pre class="mt-1 overflow-auto border border-line bg-panel p-3 font-mono text-xs">{c.sql}{c.args?.length ? '\n' + JSON.stringify(c.args, null, 2) : ''}</pre>{/each}
    {#snippet footer()}<button class="btn" onclick={() => { preview = null; pending = null; }}>{t('common.cancel')}</button><button class="btn-danger" onclick={confirmRun}>{t('notebook.confirmRun')}</button>{/snippet}
  </Modal>
{/if}
