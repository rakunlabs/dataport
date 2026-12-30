<script lang="ts">
  import { Play, ArrowUp, ArrowDown, CopyPlus, Trash2, ChevronDown, ChevronRight, SlidersHorizontal, GitBranch, Rows3, Timer, Maximize2, Minimize2 } from '@lucide/svelte';
  import { drag } from '@/lib/helper/drag';
  import { cellType, setCellType, takesSql, type NotebookCell, type NotebookCellType } from '@/lib/api/notebooks';
  import { connection, httpConnections, notebookConnections, type Tab } from '@/lib/stores/workspace.svelte';
  import { t } from '@/lib/i18n/index.svelte';
  import { editorOptions } from '@/lib/helper/editorOptions';
  import { prefs } from '@/lib/stores/prefs.svelte';
  import SqlEditor from '@/lib/components/editor/SqlEditor.svelte';
  import { registerEditor } from '@/lib/stores/editors.svelte';
  import NotebookTransfer from '@/lib/components/notebook/NotebookTransfer.svelte';
  import NotebookProgram from '@/lib/components/notebook/NotebookProgram.svelte';
  import ProgramEditor from '@/lib/components/editor/ProgramEditor.svelte';
  import { session } from '@/lib/stores/session.svelte';
  import NotebookHttp from '@/lib/components/notebook/NotebookHttp.svelte';

  let {
    tab,
    cell = $bindable(),
    i,
    last,
    editable,
    runnable,
    busy,
    changed,
    run,
    save,
    move,
    duplicate,
    remove,
  }: {
    tab: Tab;
    cell: NotebookCell;
    i: number;
    last: boolean;
    editable: boolean;
    runnable: boolean;
    busy: boolean;
    changed: () => void;
    run: (cell: string) => void;
    save: () => void;
    move: (i: number, by: number) => void;
    duplicate: (c: NotebookCell) => void;
    remove: (c: NotebookCell) => void;
  } = $props();

  const conn = $derived(connection(cell.connection_id));
  let settings = $state(false);

  const type = $derived(cellType(cell));
  const hasSql = $derived(takesSql(cell));
  // SQL put aside while the cell takes none comes back with the next type
  // that runs it.
  let asideSql = '';
  let asideConnection = '';
  function fitSql() {
    const sql = takesSql(cell);
    if (!sql && cell.sql) {
      asideSql = cell.sql;
      cell.sql = '';
    } else if (sql && !cell.sql) cell.sql = asideSql || 'SELECT 1;';
    const choices = cell.request ? httpConnections() : sql ? notebookConnections() : [];
    if (!choices.some((c) => c.id === cell.connection_id)) {
      if (notebookConnections().some((c) => c.id === cell.connection_id)) asideConnection = cell.connection_id;
      cell.connection_id = choices.find((c) => c.id === asideConnection)?.id ?? (cell.request ? (choices[0]?.id ?? '') : '');
    }
  }
  function setType(next: NotebookCellType) {
    setCellType(cell, next, httpConnections().find((c) => !c.read_only)?.id);
    fitSql();
    changed();
  }
  // The editor grows with its SQL, from 3 to 24 lines, then scrolls; the
  // extra pixels are its padding and a horizontal scrollbar.
  const lineHeight = $derived(Math.round(prefs.editorFontSize * prefs.lineHeight));
  const fitHeight = $derived(Math.min(24, Math.max(3, (cell.program?.code ?? cell.sql).split('\n').length)) * lineHeight + 24);
  // A height the user dragged the editor to wins over the fit, until a
  // double-click on the handle fits it again.
  let dragged = $state(0);
  const editorHeight = $derived(dragged || fitHeight);
  function resizeEditor(e: PointerEvent) {
    const start = editorHeight;
    drag(e, (_, dy) => (dragged = Math.min(4000, Math.max(lineHeight * 2 + 24, start + dy))));
  }

  // Full screen gives a long SQL the whole window, with the cell's
  // settings and transfer still at hand; Escape leaves it.
  let full = $state(false);
  function toggleFull() {
    full = !full;
    if (full) queueMicrotask(() => editor?.focus());
  }

  // The cell the user works in is the notebook tab's editor for the
  // assistant: it reads its statement and puts SQL there.
  let editor: SqlEditor | undefined = $state();
  let release: (() => void) | undefined;
  function claim() {
    const e = editor;
    if (!e) return;
    release?.();
    release = registerEditor(tab.id, {
      get cell() {
        return { path: cell.path, connection: connection(cell.connection_id)?.name ?? '', sql: cell.sql };
      },
      selection: () => e.selection(),
      focus: () => e.focusInfo(),
      insert: (text) => e.insert(text),
      replaceRange: (from, to, text) => e.replaceRange(from, to, text),
    });
  }
  $effect(() => () => release?.());
</script>

<svelte:window onkeydown={(e) => { if (full && e.key === 'Escape' && !e.defaultPrevented) { e.preventDefault(); full = false; } }} />

<section class={full ? 'fixed inset-0 z-40 flex flex-col bg-bg shadow-dialog' : 'border-b border-line'} aria-modal={full ? 'true' : undefined} role={full ? 'dialog' : undefined} aria-label={full ? cell.path : undefined}>
  <div class="flex min-h-9 items-center gap-1 overflow-x-auto bg-panel px-2">
    <button class="icon-btn shrink-0" onclick={() => { cell.collapsed = !cell.collapsed; if (editable) changed(); }} title={t(cell.collapsed ? 'notebook.expand' : 'notebook.collapse')} aria-label={t(cell.collapsed ? 'notebook.expand' : 'notebook.collapse')} aria-expanded={!cell.collapsed}>{#if cell.collapsed}<ChevronRight size={14} />{:else}<ChevronDown size={14} />{/if}</button>
    <span class="w-5 shrink-0 text-center font-mono text-xs text-faint">{i + 1}</span>
    <input class="input w-32 shrink-0 font-mono text-xs" bind:value={cell.path} oninput={changed} readonly={!editable || busy || tab.running} aria-label={t('notebook.path')} />
    {#if hasSql || cell.request}<select class="input w-44 shrink-0 text-xs" bind:value={cell.connection_id} disabled={!editable || busy || tab.running} onchange={changed} aria-label={t('notebook.connection')}><option value="">{t('notebook.chooseConnection')}</option>{#each cell.request ? httpConnections() : notebookConnections() as c}<option value={c.id}>{c.name}</option>{/each}</select>{/if}
    {#if conn?.production}<span class="pill-prod">{t('conn.prodShort')}</span>{/if}
    <span class={cell.write ? 'pill-rw' : 'pill-ro'}>{t(cell.write ? 'notebook.write' : 'notebook.readOnly')}</span>
    <div class="flex-1"></div>
    <button class="btn shrink-0" disabled={!runnable || busy || tab.running || tab.dirty || !cell.enabled} onclick={() => run(cell.path)} title={t('notebook.runCell')}><Play size={12} />{t('notebook.runCell')}</button>
    <button class="icon-btn shrink-0" aria-pressed={full} onclick={toggleFull} title={t(full ? 'notebook.exitFullScreen' : 'notebook.fullScreen')} aria-label={t(full ? 'notebook.exitFullScreen' : 'notebook.fullScreen')}>{#if full}<Minimize2 size={13} />{:else}<Maximize2 size={13} />{/if}</button>
    <button class="icon-btn shrink-0" disabled={!editable || busy || tab.running || i === 0} onclick={() => move(i, -1)} title={t('notebook.up')} aria-label={t('notebook.up')}><ArrowUp size={13} /></button>
    <button class="icon-btn shrink-0" disabled={!editable || busy || tab.running || last} onclick={() => move(i, 1)} title={t('notebook.down')} aria-label={t('notebook.down')}><ArrowDown size={13} /></button>
    <button class="icon-btn shrink-0" disabled={!editable || busy || tab.running} onclick={() => duplicate(cell)} title={t('notebook.duplicate')} aria-label={t('notebook.duplicate')}><CopyPlus size={13} /></button>
    <button class="icon-btn shrink-0" disabled={!editable || busy || tab.running} onclick={() => remove(cell)} title={t('common.delete')} aria-label={t('common.delete')}><Trash2 size={13} /></button>
  </div>
  {#if !cell.collapsed || full}
    {#if editable || cell.description}
      <input class="h-7 w-full border-t border-line-soft bg-transparent px-3 text-xs text-fg-2 outline-none placeholder:text-faint focus:bg-panel" bind:value={cell.description} readonly={!editable || busy || tab.running} oninput={changed} placeholder={t('notebook.description')} aria-label={t('notebook.description')} />
    {/if}
    {#if hasSql || cell.program}
    <!-- svelte-ignore a11y_no_static_element_interactions -->
    <div class="isolate border-y border-line-soft {full ? 'min-h-0 flex-1' : ''}" style={full ? '' : `height:${editorHeight}px`} onfocusin={claim}>{#if cell.program}{@const program = cell.program}<ProgramEditor value={program.code} reads={cell.dependencies} calls={program.calls} onchange={(v) => { program.code = v; changed(); }} onrun={() => run(cell.path)} onsave={save} readonly={!editable || busy || tab.running} options={editorOptions(prefs)} />{:else}<SqlEditor bind:this={editor} value={cell.sql} dbType={conn?.db_type || 'postgres'} onchange={(v) => { cell.sql = v; changed(); }} onrun={() => run(cell.path)} runsWhole onsave={save} readonly={!editable || busy || tab.running} options={editorOptions(prefs)} />{/if}</div>
    {#if !full}
      <div class="-mt-px h-1.5 cursor-row-resize transition-colors hover:bg-accent/50" onpointerdown={resizeEditor} ondblclick={() => (dragged = 0)} role="separator" aria-orientation="horizontal" aria-label={t('notebook.resizeEditor')} title={t('notebook.resizeEditor')}></div>
    {/if}
    {/if}
    <div class="flex min-h-8 shrink-0 flex-wrap items-center gap-x-4 gap-y-1 px-3 py-1 text-xs">
      <fieldset disabled={!editable || busy || tab.running} class="flex flex-wrap items-center gap-x-4 gap-y-1">
        {#each hasSql ? ['enabled', 'output', 'template', 'write'] : ['enabled', 'output'] as key}
          <label class="flex items-center gap-1.5"><input type="checkbox" disabled={key === 'write' && type !== 'sql'} checked={cell[key as 'enabled']} onchange={(e) => { cell[key as 'enabled'] = e.currentTarget.checked; changed(); }} />{t(`notebook.${key}`)}</label>
        {/each}
        <label class="flex items-center gap-1.5" title={t('notebook.manualHint')}><input type="checkbox" checked={!!cell.manual} disabled={!!cell.sink?.given || !!cell.transfer?.given} onchange={(e) => { cell.manual = e.currentTarget.checked || undefined; changed(); }} />{t('notebook.manual')}</label>
        <label class="flex items-center gap-1.5">{t('notebook.cellType')}
          <select class="input h-6 w-auto py-0 text-xs" value={type} onchange={(e) => setType(e.currentTarget.value as NotebookCellType)}>
            <option value="sql">SQL</option>
            <option value="transfer">{t('notebook.transfer')}</option>
            <option value="sink">{t('notebook.httpSink')}</option>
            <option value="request">{t('notebook.httpSource')}</option>
            <option value="compare">{t('notebook.compare')}</option>
            <option value="check">{t('notebook.check')}</option>
            {#if session.user?.notebook_programs || cell.program}<option value="program">{t('notebook.program')}</option>{/if}
          </select>
        </label>
      </fieldset>
      <div class="ml-auto flex min-w-0 items-center gap-1.5">
        <!-- What differs from the defaults shows while the settings are closed. -->
        {#if !settings}
          {#if cell.dependencies.length}<span class="chip max-w-48 font-mono" title={t('notebook.dependencies')}><GitBranch size={11} class="shrink-0" /><span class="truncate">{cell.dependencies.join(', ')}</span></span>{/if}
          {#if cell.max_rows}<span class="chip tabular-nums" title={t('notebook.rows')}><Rows3 size={11} />{cell.max_rows}</span>{/if}
          {#if cell.timeout_sec}<span class="chip tabular-nums" title={t('notebook.timeout')}><Timer size={11} />{cell.timeout_sec}s</span>{/if}
        {/if}
        <button class="btn h-6 shrink-0 px-1.5 text-xs {settings ? 'bg-active text-fg' : 'text-muted'}" onclick={() => (settings = !settings)} aria-expanded={settings}>
          <SlidersHorizontal size={12} />{t('notebook.details')}{#if settings}<ChevronDown size={12} />{:else}<ChevronRight size={12} />{/if}
        </button>
      </div>
    </div>
    {#if settings}
      <fieldset disabled={!editable || busy || tab.running} class="grid shrink-0 items-end gap-3 border-t border-line-soft bg-panel px-3 py-3 text-xs sm:grid-cols-[minmax(0,2fr)_minmax(0,1fr)_minmax(0,1fr)]">
        <label class="flex flex-col gap-1 text-fg-2">{t('notebook.dependencies')}<input class="input font-mono text-xs" value={cell.dependencies.join(', ')} placeholder="cell1, cell2" onchange={(e) => { cell.dependencies = e.currentTarget.value.split(',').map((x) => x.trim()).filter(Boolean); changed(); }} /></label>
        <label class="flex flex-col gap-1 text-fg-2">{t('notebook.rows')}<input class="input text-xs tabular-nums" type="number" min="-1" bind:value={cell.max_rows} oninput={changed} /></label>
        <label class="flex flex-col gap-1 text-fg-2">{t('notebook.timeout')}<input class="input text-xs tabular-nums" type="number" min="0" max="86400" bind:value={cell.timeout_sec} oninput={changed} /></label>
      </fieldset>
    {/if}
    <div class={full ? 'max-h-[45vh] shrink-0 overflow-auto' : ''}><NotebookTransfer {cell} onchange={changed} onsource={() => { fitSql(); changed(); }} disabled={!editable || busy || tab.running} />
      <NotebookProgram {cell} others={(tab.notebook?.document.cells ?? []).filter((c) => c.id !== cell.id)} onchange={changed} disabled={!editable || busy || tab.running} />
      <NotebookHttp {cell} paths={(tab.notebook?.document.cells ?? []).filter((c) => c.id !== cell.id && !c.write).map((c) => c.path)} onchange={changed} onsource={() => { fitSql(); changed(); }} disabled={!editable || busy || tab.running} /></div>
  {/if}
</section>
