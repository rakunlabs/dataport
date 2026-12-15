<script lang="ts">
  import { drag } from '@/lib/helper/drag';
  import { keepEdits } from '@/lib/stores/edits.svelte';
  import { t } from '@/lib/i18n/index.svelte';
  import { Play, Square, Save, Lock, SquareArrowOutUpRight, CopyPlus, Check, Undo2, Activity, WrapText, Sparkles, AlignLeft, ListVideo, SlidersHorizontal, LoaderCircle, FileDown } from '@lucide/svelte';
  import ExplainDialog from '@/lib/components/dialogs/ExplainDialog.svelte';
  import type { SQLNamespace } from '@codemirror/lang-sql';
  import SqlEditor from '@/lib/components/editor/SqlEditor.svelte';
  import ResultPanel from '@/lib/components/result/ResultPanel.svelte';
  import RunTimer from '@/lib/components/result/RunTimer.svelte';
  import DbIcon from '@/lib/components/ui/DbIcon.svelte';
  import { cancel, cancelPending, connection, endTx, explain, explainOptions, exportQuery, loadColumns, loadObjects, loadSchemas, persist, run, runInNewTab, saveExplainOptions, saveTab, setManualTx, setSelfReadOnly, openNotebook, ws, workspaceConnections, type Tab } from '@/lib/stores/workspace.svelte';
  import type { SqlCatalog } from '@/lib/components/editor/editorSetup';
  import type { InlineState } from '@/lib/components/editor/inlineComplete';
  import { defaultSchemas } from '@/lib/helper/sourceTable';
  import { qualifiers, tableRefs } from '@/lib/helper/sqlTables';
  import type { ExplainOptions } from '@/lib/api/types';
  import { prefs, savePrefs } from '@/lib/stores/prefs.svelte';
  import { session } from '@/lib/stores/session.svelte';
  import { editorOptions } from '@/lib/helper/editorOptions';
  import TreeMenu, { type MenuItem } from '@/lib/components/workspace/TreeMenu.svelte';
  import { fmtNumber } from '@/lib/i18n/index.svelte';
  import { errorMessage, toast } from '@/lib/stores/toast.svelte';
  import { registerEditor } from '@/lib/stores/editors.svelte';

  let { tab }: { tab: Tab } = $props();

  let editor: SqlEditor | undefined = $state();

  // The assistant reads the selection and inserts at the cursor.
  $effect(() => {
    const e = editor;
    if (!e) return;
    return registerEditor(tab.id, {
      selection: () => e.selection(),
      focus: () => e.focusInfo(),
      insert: (text) => e.insert(text),
      replaceRange: (from, to, text) => e.replaceRange(from, to, text),
    });
  });
  let split = $state(45);
  // Results show once something ran; closing them gives the editor the room.
  const showResults = $derived(!!tab.result || !!tab.error || tab.running);
  let container: HTMLDivElement;

  const conn = $derived(connection(tab.connectionId));

  // The user's own read-only choice on a connection they may write.
  let switching = $state(false);
  async function toggleReadOnly() {
    if (!conn) return;
    const on = !conn.read_only;
    // An open transaction would still hold its writes; it is rolled back.
    if (on && tab.txOpen && !confirm(t('conn.selfReadOnlyTx'))) return;
    switching = true;
    try {
      if (on && tab.txOpen) await endTx(tab, false);
      await setSelfReadOnly(conn.id, on);
      toast(t(on ? 'conn.selfReadOnlyOn' : 'conn.selfReadOnlyOff', { name: conn.name }), 'success', 1800);
    } catch (e) {
      toast(errorMessage(e), 'error');
    } finally {
      switching = false;
    }
  }

  // Ctrl+\ runs into a result of its own, side by side with others, except
  // in a manual transaction, which runs one statement at a time.
  const besideRuns = $derived(!(tab.manualTx && conn?.manual_tx));

  // Table names of the loaded tree feed the editor's autocompletion.
  const schema = $derived.by(() => {
    const ns: Record<string, Record<string, string[]>> = {};
    const prefix = tab.connectionId + '|';
    for (const [key, node] of Object.entries(ws.objects)) {
      if (!key.startsWith(prefix)) continue;
      const s = key.slice(prefix.length);
      ns[s] = {};
      for (const o of node.items) {
        const cols = ws.columns[`${prefix}${s}|${o.name}`]?.items.map((c) => c.name) ?? [];
        ns[s][o.name] = cols;
      }
    }
    return ns as SQLNamespace;
  });

  // The catalog completes tables and columns, loading what a script names
  // when it is asked for.
  const catalog: SqlCatalog = {
    defaultSchema,
    tables: () => ws.objects[`${tab.connectionId}|${defaultSchema()}`]?.items ?? [],
    schemas: () => ws.schemas[tab.connectionId]?.items ?? [],
    columns: (schema, table) => {
      const found = resolveTable(schema, table);
      return found ? ws.columns[`${tab.connectionId}|${found.schema}|${found.table}`]?.items : undefined;
    },
    prepare: async (sql) => {
      const id = tab.connectionId;
      const c = connection(id);
      // Own-account connections without an account would ask for one.
      if (!c || (c.user_credentials && !c.credential_user)) return;
      await loadSchemas(id);
      const schemas = ws.schemas[id]?.items ?? [];
      const wanted = new Set([defaultSchema(), ...qualifiers(sql).map((q) => matchName(schemas, q)).filter((s): s is string => !!s)]);
      await Promise.all([...wanted].filter(Boolean).map((s) => loadObjects(id, s)));
      const tables = tableRefs(sql)
        .map((r) => resolveTable(r.schema, r.table))
        .filter((r): r is { schema: string; table: string } => !!r);
      await Promise.all(tables.slice(0, 12).map((r) => loadColumns(id, r.schema, r.table)));
    },
  };

  // The schema names without one are looked for in: the database's usual
  // one when the connection has it, else the first listed, which the
  // server puts first for the current schema.
  function defaultSchema(): string {
    const list = ws.schemas[tab.connectionId]?.items ?? [];
    const db = conn?.database ?? '';
    for (const s of [...defaultSchemas(conn?.db_type ?? ''), db]) {
      const m = s && matchName(list, s);
      if (m) return m;
    }
    return list[0] ?? '';
  }

  function matchName(list: string[], name: string): string | undefined {
    return list.find((x) => x === name) ?? list.find((x) => x.toLowerCase() === name.toLowerCase());
  }

  // resolveTable finds a written table among the loaded ones: in its
  // schema, or without one in the default schema, then in any other.
  function resolveTable(schema: string, table: string): { schema: string; table: string } | undefined {
    const id = tab.connectionId;
    const schemas = ws.schemas[id]?.items ?? [];
    const look = (s: string) => {
      const name = matchName((ws.objects[`${id}|${s}`]?.items ?? []).map((o) => o.name), table);
      return name ? { schema: s, table: name } : undefined;
    };
    if (schema) {
      const s = matchName(schemas, schema);
      return s ? look(s) : undefined;
    }
    const first = defaultSchema();
    return (first ? look(first) : undefined) ?? schemas.filter((s) => s !== first).map(look).find(Boolean);
  }

  // Alt+letter shortcuts are Ctrl+Option+letter on macOS, where Option
  // types characters.
  const altKeys = /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent) ? 'Ctrl+Option+' : 'Alt+';

  // Wrapping is a preference, shared with Settings → Editor.
  function toggleWrap() {
    prefs.wrap = !prefs.wrap;
    savePrefs();
  }

  // Inline completion is a preference too; the button turns it off quickly.
  function toggleAiComplete() {
    prefs.aiComplete = !prefs.aiComplete;
    savePrefs();
    inline = { kind: 'idle' };
  }

  // What inline completion is doing, shown on its button. A finished
  // request shows its outcome for a few seconds, then the button rests.
  let inline = $state<InlineState>({ kind: 'idle' });
  let inlineTimer: ReturnType<typeof setTimeout> | undefined;
  function oninline(s: InlineState) {
    clearTimeout(inlineTimer);
    inline = s;
    if (s.kind === 'shown' || s.kind === 'empty') inlineTimer = setTimeout(() => (inline = { kind: 'idle' }), 4000);
  }
  $effect(() => () => clearTimeout(inlineTimer));

  const inlineTitle = $derived.by(() => {
    if (!prefs.aiComplete) return t('editor.aiCompleteOff');
    switch (inline.kind) {
      case 'waiting': return t('editor.aiState.waiting');
      case 'asking': return t('editor.aiState.asking');
      case 'shown': return inline.cached ? t('editor.aiState.cached') : t('editor.aiState.shown', { ms: inline.ms });
      case 'empty': return t('editor.aiState.empty', { ms: inline.ms });
      case 'error': return t('editor.aiState.error', { error: inline.message });
      case 'off': return t('editor.aiState.off', { error: inline.message });
      default: return t('editor.aiCompleteOn');
    }
  });

  function onchange(v: string) {
    tab.sql = v;
    tab.dirty = true;
    persist();
  }

  async function save() {
    let name = tab.title;
    if (!tab.savedId) {
      const input = prompt(t('query.saveName'), tab.title);
      if (!input) return;
      name = input;
    }
    try {
      await saveTab(tab.id, name);
      toast(t('query.saved'), 'success', 1500);
    } catch (e) {
      toast(errorMessage(e), 'error');
    }
  }

  function startDrag(e: PointerEvent) {
    const rect = container.getBoundingClientRect();
    drag(e, (_dx, _dy, ev) => (split = Math.min(85, Math.max(15, ((ev.clientY - rect.top) / rect.height) * 100))));
  }

  // A statement's run button runs it here or in a new tab, as the settings
  // say; a right click (or Alt-click) offers both.
  let stmtMenu = $state<{ x: number; y: number; items: MenuItem[] } | null>(null);

  function runStatement(sql: string, e: MouseEvent) {
    const here = () => run(tab.id, sql);
    const beside = () => run(tab.id, sql, 'append');
    const elsewhere = () => runInNewTab(tab.connectionId, sql, '', tab.maxRows, tab.timeoutSec);

    if (e.button === 2 || e.altKey) {
      stmtMenu = {
        x: e.clientX,
        y: e.clientY,
        items: [
          { label: t('editor.runHere'), icon: Play, action: here },
          { label: t('editor.runNewResult'), icon: CopyPlus, hidden: !tab.result && !besideRuns, action: beside },
          { label: t('editor.runNewTab'), icon: SquareArrowOutUpRight, action: elsewhere },
          { label: t('explain.menu'), icon: Activity, hidden: !conn?.explain?.supported, action: () => openExplain(sql) },
          ...exportItems(sql),
        ],
      };
      return;
    }

    if (prefs.resultInNewTab) elsewhere();
    else return here();
  }

  // Export to a file runs a statement on the server and downloads every row
  // without showing them, as DBeaver's "Export From Query".
  function exportItems(sql: string): MenuItem[] {
    return [
      { label: t('query.exportCsv'), icon: FileDown, action: () => void exportQuery(tab.id, sql, 'csv') },
      { label: t('query.exportJson'), icon: FileDown, action: () => void exportQuery(tab.id, sql, 'json') },
    ];
  }

  function openExportMenu(e: MouseEvent) {
    const sql = editor?.currentStatement() ?? tab.sql;
    if (!sql.trim()) return;
    const r = (e.currentTarget as HTMLElement).getBoundingClientRect();
    stmtMenu = { x: r.left, y: r.bottom + 4, items: exportItems(sql) };
  }

  // Explain asks for its options first, as DBeaver does, then shows the
  // plan as a result of its own.
  let explaining = $state<string | null>(null);

  function openExplain(sql?: string) {
    const text = (sql ?? editor?.currentStatement() ?? tab.sql).trim();
    if (!text || !conn?.explain?.supported) return;
    explaining = text;
  }

  function doExplain(o: ExplainOptions) {
    const sql = explaining;
    explaining = null;
    if (!sql) return;
    saveExplainOptions(o);
    void explain(tab.id, sql, o);
  }

  // Row choices for a run: the connection default, fixed sizes, or as
  // many as the server allows.
  const rowChoices = $derived.by(() => {
    const limit = conn?.max_rows_limit ?? 0;
    return [100, 1000, 10000, 100000].filter((n) => !limit || n <= limit);
  });

  // Time limits a run may have; with a server cap, longer ones are dropped.
  const timeoutChoices = $derived.by(() => {
    const cap = (conn?.max_timeout_ms ?? 0) / 1000;
    return [30, 60, 300, 900, 3600].filter((n) => !cap || n <= cap);
  });

  function seconds(n: number) {
    return n >= 60 ? t('editor.minutes', { n: n / 60 }) : t('editor.seconds', { n });
  }

  // Row and time limits live behind a button, to keep the toolbar short.
  let limitsOpen = $state(false);
  const limitsChanged = $derived(tab.maxRows !== 0 || tab.timeoutSec !== -1);

  function changeTimeout(e: Event) {
    tab.timeoutSec = Number((e.target as HTMLSelectElement).value);
    persist();
  }

  function changeRows(e: Event) {
    tab.maxRows = Number((e.target as HTMLSelectElement).value);
    persist();
  }

  function changeConnection(e: Event) {
    const select = e.target as HTMLSelectElement;
    if (!keepEdits(tab.result?.results)) {
      select.value = tab.connectionId;
      return;
    }
    cancelPending(tab);
    tab.connectionId = select.value;
    tab.result = null;
    persist();
  }

  // The transaction belongs to the connection; the tab cannot move while
  // one is open.
  const txAvailable = $derived(!!conn?.manual_tx);

  // An open transaction is ended by Commit or Rollback, never by the toggle.
  function toggleTx() {
    if (!tab.txOpen) setManualTx(tab, !tab.manualTx);
  }

  async function rollback() {
    if (!confirm(t('tx.rollbackConfirm', { n: tab.txStatements }))) return;
    await endTx(tab, false);
  }
</script>

<svelte:window onclick={() => (limitsOpen = false)} onkeydown={(e) => e.key === 'Escape' && (limitsOpen = false)} />

<div class="flex h-full min-h-0 flex-col" bind:this={container}>
  <div class="toolbar">
    {#if tab.running}
      <button class="btn-danger" onclick={() => cancel(tab.id)} disabled={tab.cancelling}><Square size={12} fill="currentColor" /> {t('query.stop')}</button>
      <button class="btn" onclick={() => editor?.run()} disabled={!tab.sql.trim()} title={t('query.runParallel')}>
        <Play size={12} fill="currentColor" /> {t('query.run')}
      </button>
      {#if besideRuns}
        <button class="btn" onclick={() => editor?.run(true)} disabled={!tab.sql.trim()} title="{t('query.runNewResult')} (Ctrl+\)" aria-label={t('query.runNewResult')}>
          <CopyPlus size={13} />
        </button>
      {/if}
    {:else}
      <div class="flex">
        <button class="btn-primary rounded-r-none" onclick={() => editor?.run()} disabled={!tab.sql.trim()} title="{t('query.runHint')} (Ctrl+Enter)">
          <Play size={12} fill="currentColor" /> {t('query.run')}
        </button>
        <button
          class="btn-primary rounded-l-none border-l border-white/25 px-1.5"
          onclick={() => editor?.run(true)}
          disabled={!tab.sql.trim() || (!tab.result && !besideRuns)}
          title="{t('query.runNewResult')} (Ctrl+\)"
          aria-label={t('query.runNewResult')}
        >
          <CopyPlus size={13} />
        </button>
      </div>
      <button class="icon-btn" onclick={() => editor?.script()} disabled={!tab.sql.trim()} title="{t('query.runScript')} ({altKeys}X)" aria-label={t('query.runScript')}><ListVideo size={15} /></button>
    {/if}
    {#if conn?.explain?.supported}
      <button class="btn" onclick={() => openExplain()} disabled={!tab.sql.trim()} title="{t('explain.button')} (Ctrl+Shift+E)">
        <Activity size={13} /> {t('explain.button')}
      </button>
    {/if}
    <button class="btn" onclick={save} title="Ctrl+S"><Save size={14} /> {tab.savedId ? t('query.save') : t('query.saveAs')}</button>
    <button class="icon-btn" onclick={(e) => { e.stopPropagation(); openExportMenu(e); }} disabled={!tab.sql.trim()} title={t('query.exportHint')} aria-label={t('query.export')}><FileDown size={14} /></button>
    <button class="icon-btn" onclick={() => editor?.format()} disabled={!tab.sql.trim()} title="{t('editor.format')} (Ctrl+Shift+F)" aria-label={t('editor.format')}><AlignLeft size={14} /></button>
    <button class="icon-btn" aria-pressed={prefs.wrap} onclick={toggleWrap} title="{t('editor.wrap')} ({altKeys}Z)" aria-label={t('editor.wrap')}><WrapText size={14} /></button>
    {#if session.user?.ai_complete}
      <button
        class="icon-btn relative {prefs.aiComplete && (inline.kind === 'error' || inline.kind === 'off') ? 'text-danger' : ''}"
        aria-pressed={prefs.aiComplete}
        onclick={toggleAiComplete}
        title={inlineTitle}
        aria-label={t('editor.aiComplete')}
      >
        {#if prefs.aiComplete && inline.kind === 'asking'}
          <LoaderCircle size={14} class="animate-spin text-accent" />
        {:else}
          <Sparkles size={14} />
        {/if}
        {#if prefs.aiComplete && inline.kind === 'waiting'}
          <span class="absolute top-1 right-1 size-1.5 rounded-full bg-accent/60" aria-hidden="true"></span>
        {:else if prefs.aiComplete && (inline.kind === 'error' || inline.kind === 'off')}
          <span class="absolute top-1 right-1 size-1.5 rounded-full bg-danger" aria-hidden="true"></span>
        {/if}
      </button>
      {#if prefs.aiComplete && (inline.kind === 'shown' || inline.kind === 'empty')}
        <span class="text-2xs whitespace-nowrap text-muted tabular-nums" role="status">
          {inline.kind === 'shown' ? (inline.cached ? t('editor.aiState.cachedShort') : `${inline.ms} ms`) : t('editor.aiState.emptyShort')}
        </span>
      {/if}
    {/if}
    {#if session.user?.can_use_notebooks}
      <button class="btn" onclick={() => openNotebook('', tab.sql, tab.connectionId)}>{t('notebook.fromQuery')}</button>
    {/if}

    <div class="toolbar-sep"></div>

    <label class="relative flex min-w-24 shrink items-center">
      <span class="pointer-events-none absolute left-2 flex">{#if conn}<DbIcon type={conn.db_type} size={12} />{/if}</span>
      <select class="input h-[26px] w-auto min-w-0 max-w-64 truncate pl-7 text-sm" value={tab.connectionId} onchange={changeConnection} disabled={tab.running || tab.txOpen} title={tab.txOpen ? t('tx.connectionLocked') : undefined} aria-label={t('query.connection')}>
        {#each workspaceConnections() as c (c.id)}
          <option value={c.id}>{c.name}</option>
        {/each}
      </select>
    </label>
    {#if conn?.production}<span class="pill-prod" title={t('conn.productionHint')}>{t('conn.prodShort')}</span>{/if}
    {#if conn?.can_write}
      <!-- On a connection the user may write, the pill switches read-only on and off for them. -->
      <button
        class={conn.read_only ? 'pill-ro hover:opacity-80' : 'pill-rw hover:opacity-80'}
        title={conn.read_only ? t('conn.selfReadOnlyHint') : t('conn.writeToggleHint')}
        aria-pressed={conn.read_only}
        disabled={tab.running || switching}
        onclick={toggleReadOnly}
      >
        {#if conn.read_only}<Lock size={10} /> {t('conn.readOnlyShort')}{:else}{t('conn.rwShort')}{/if}
      </button>
    {:else if conn?.read_only}
      <span class="pill-ro" title={t('conn.readOnlyHint')}><Lock size={10} /> {t('conn.readOnlyShort')}</span>
    {:else if conn}
      <span class="pill-rw" title={t('conn.writeHint')}>{t('conn.rwShort')}</span>
    {/if}

    {#if txAvailable}
      <div class="toolbar-sep"></div>
      <button
        class="btn {tab.manualTx ? 'border-accent bg-accent-soft text-fg' : ''}"
        aria-pressed={tab.manualTx}
        onclick={toggleTx}
        disabled={tab.running || tab.txEnding || tab.txOpen}
        title={tab.txOpen ? t('tx.toggleLocked') : tab.manualTx ? t('tx.onHint') : t('tx.offHint')}
      >
        <span class="font-mono text-xs font-semibold">TX</span>
        {tab.manualTx ? t('tx.manual') : t('tx.auto')}
      </button>
      {#if tab.manualTx}
        {#if tab.txOpen}
          <span class="pill border border-warn/50 bg-warn-soft text-warn" title={t('tx.openHint')}>
            <span class="size-1.5 rounded-full bg-warn"></span>
            {t('tx.open', { count: tab.txStatements })}
          </span>
        {/if}
        <button class="btn" onclick={() => endTx(tab, true)} disabled={!tab.txOpen || tab.running || tab.txEnding} title={t('tx.commitHint')}>
          <Check size={13} class="text-ok" /> {t('tx.commit')}
        </button>
        <button class="btn" onclick={rollback} disabled={!tab.txOpen || tab.running || tab.txEnding} title={t('tx.rollbackHint')}>
          <Undo2 size={13} class="text-danger" /> {t('tx.rollback')}
        </button>
      {/if}
    {/if}

    <div class="flex-1"></div>
    {#if tab.running}<RunTimer {tab} />{/if}
    {#if conn}
      <div class="relative">
        <button
          class="icon-btn relative"
          class:bg-active={limitsOpen}
          aria-haspopup="dialog"
          aria-expanded={limitsOpen}
          onclick={(e) => {
            e.stopPropagation();
            limitsOpen = !limitsOpen;
          }}
          title={t('editor.limits')}
          aria-label={t('editor.limits')}
        >
          <SlidersHorizontal size={14} />
          {#if limitsChanged}<span class="absolute top-1 right-1 size-1.5 rounded-full bg-accent" aria-hidden="true"></span>{/if}
        </button>
        {#if limitsOpen}
          <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions -->
          <div class="popover absolute top-8 right-0 z-40 w-64 space-y-2.5 p-3" role="dialog" aria-label={t('editor.limits')} tabindex="-1" onclick={(e) => e.stopPropagation()}>
            <label class="block text-xs text-muted" title={t('conn.limitsHint')}>
              <span class="mb-1 block">{t('editor.rows')}</span>
              <select class="input h-7 w-full text-xs tabular-nums" value={tab.maxRows} onchange={changeRows}>
                <option value={0}>{t('editor.rowsDefault', { n: fmtNumber(conn.max_rows) })}</option>
                {#each rowChoices.filter((n) => n !== conn.max_rows) as n (n)}<option value={n}>{fmtNumber(n)}</option>{/each}
                <option value={-1}>{conn.max_rows_limit ? t('editor.rowsMax', { n: fmtNumber(conn.max_rows_limit) }) : t('editor.rowsAll')}</option>
              </select>
            </label>
            <label class="block text-xs text-muted" title={t('editor.timeoutHint')}>
              <span class="mb-1 block">{t('editor.timeout')}</span>
              <select class="input h-7 w-full text-xs tabular-nums" value={tab.timeoutSec} onchange={changeTimeout}>
                <option value={-1}>{conn.timeout_ms ? t('editor.rowsDefault', { n: seconds(conn.timeout_ms / 1000) }) : t('editor.noLimitDefault')}</option>
                {#if !conn.max_timeout_ms}<option value={0}>{t('editor.noLimit')}</option>{/if}
                {#each timeoutChoices.filter((n) => n * 1000 !== conn.timeout_ms) as n (n)}<option value={n}>{seconds(n)}</option>{/each}
              </select>
            </label>
            {#if limitsChanged}
              <button
                class="text-xs text-accent hover:underline"
                onclick={() => {
                  tab.maxRows = 0;
                  tab.timeoutSec = -1;
                  persist();
                }}
              >{t('editor.limitsReset')}</button>
            {/if}
          </div>
        {/if}
      </div>
    {/if}
  </div>

  <div class="min-h-0 {showResults && !tab.resultsMinimized ? '' : 'flex-1'}" style={showResults && !tab.resultsMinimized ? `height:${split}%` : ''}>
    <SqlEditor
      bind:this={editor}
      stateKey={tab.id}
      value={tab.sql}
      dbType={conn?.db_type ?? 'postgres'}
      {schema}
      {catalog}
      {onchange}
      onrun={(sql, append) => run(tab.id, sql, append ? 'append' : 'replace')}
      onrunstatement={prefs.statementRun ? runStatement : undefined}
      onsave={save}
      onexplain={conn?.explain?.supported ? openExplain : undefined}
      onwrap={toggleWrap}
      {oninline}
      options={editorOptions(prefs)}
    />
  </div>

  {#if showResults}
    {#if !tab.resultsMinimized}
      <div
        class="group relative h-px shrink-0 cursor-row-resize bg-line"
        onpointerdown={startDrag}
        role="separator"
        aria-orientation="horizontal"
      >
        <span class="absolute inset-x-0 -top-[3px] h-[7px] transition-colors group-hover:bg-accent/40"></span>
      </div>
    {/if}

    <div class={tab.resultsMinimized ? 'shrink-0 border-t border-line' : 'min-h-0 flex-1'}>
      <ResultPanel {tab} />
    </div>
  {:else}
    <div class="flex h-7 shrink-0 items-center gap-1.5 border-t border-line bg-panel px-3 text-xs text-faint">
      {t('result.empty')} <span class="kbd">Ctrl</span><span class="kbd">Enter</span>
    </div>
  {/if}
</div>

{#if stmtMenu}
  <TreeMenu x={stmtMenu.x} y={stmtMenu.y} items={stmtMenu.items} onclose={() => (stmtMenu = null)} />
{/if}

{#if explaining && conn?.explain}
  <ExplainDialog support={conn.explain} options={explainOptions()} sql={explaining} readOnly={conn.read_only} onexplain={doExplain} onclose={() => (explaining = null)} />
{/if}
