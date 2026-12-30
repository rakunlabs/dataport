<script lang="ts">
  import { Info } from '@lucide/svelte';
  import type { NotebookCell, NotebookPaging } from '@/lib/api/notebooks';
  import { httpConnections } from '@/lib/stores/workspace.svelte';
  import { t } from '@/lib/i18n/index.svelte';

  // The settings of a cell that sends to or reads from an HTTP API, or
  // compares or checks cells. paths are the cells it may take rows from;
  // onsource is told when a sink takes its rows from elsewhere.
  let { cell, paths, onchange, onsource, disabled = false }: { cell: NotebookCell; paths: string[]; onchange: () => void; onsource: () => void; disabled?: boolean } = $props();

  const headerText = (h?: Record<string, string>) => Object.entries(h ?? {}).map(([k, v]) => `${k}: ${v}`).join('\n');
  function parseHeaders(text: string): Record<string, string> | undefined {
    const out: Record<string, string> = {};
    for (const line of text.split('\n')) {
      const i = line.indexOf(':');
      const name = (i < 0 ? line : line.slice(0, i)).trim();
      if (name) out[name] = i < 0 ? '' : line.slice(i + 1).trim();
    }
    return Object.keys(out).length ? out : undefined;
  }
  // Quotes keep an empty text or one with spaces apart in the list.
  const nullText = (list?: string[]) => (list?.length ? JSON.stringify(list) : '');
  let nullError = $state(false);
  function setNulls(text: string) {
    if (!cell.sink) return;
    try {
      const v: unknown = text.trim() ? JSON.parse(text) : [];
      nullError = !Array.isArray(v) || v.some((x) => typeof x !== 'string');
      if (nullError) return;
      cell.sink.null_values = (v as string[]).length ? (v as string[]) : undefined;
      onchange();
    } catch {
      nullError = true;
    }
  }
  const pagingTypes = ['next', 'link', 'cursor', 'page', 'offset'] as const;
  function setPaging(type: string) {
    if (!cell.request) return;
    const old = cell.request.paging;
    cell.request.paging = type
      ? {
          type: type as NotebookPaging['type'],
          path: type === 'next' || type === 'cursor' ? (old?.path ?? '') : undefined,
          param: type === 'cursor' || type === 'page' || type === 'offset' ? (old?.param ?? (type === 'cursor' ? 'cursor' : type)) : undefined,
          start: type === 'page' ? 1 : 0,
        }
      : undefined;
    onchange();
  }
  const programRows = '@program';
  function setFrom(v: string) {
    if (!cell.sink) return;
    const given = v === programRows;
    cell.sink.from = given ? undefined : v || undefined;
    cell.sink.given = given || undefined;
    if (given) cell.manual = true;
    onsource();
  }
  function setFormat(v: string) {
    if (!cell.sink) return;
    const csv = v === 'csv';
    cell.sink.format = csv ? 'csv' : undefined;
    cell.sink.columns = undefined;
    cell.sink.body = csv ? '' : '{"rows": {{ .rows | json }}}';
    // A file usually holds every row.
    cell.sink.batch = csv ? 1000000 : 1000;
    onchange();
  }
  const count = (text: string) => (text.trim() === '' ? undefined : Math.max(0, Math.trunc(Number(text)) || 0));
  const field = 'flex min-w-0 flex-col gap-1 text-fg-2';
</script>

{#snippet title(text: string, hint: string)}
  <div class="flex items-center gap-1.5 font-medium text-fg-2">{text}<span class="flex cursor-help text-faint" title={hint}><Info size={13} /></span></div>
{/snippet}

{#snippet headers(target: { headers?: Record<string, string> })}
  <label class={field}>{t('notebook.httpHeaders')}<textarea class="input min-h-12 p-2 font-mono text-xs" spellcheck="false" placeholder={'X-User: dataport:{{ .user }}'} value={headerText(target.headers)} onchange={(e) => { target.headers = parseHeaders(e.currentTarget.value); onchange(); }}></textarea></label>
{/snippet}

{#snippet cellSelect(value: string, label: string, set: (v: string) => void, none: string)}
  <label class={field}>{label}<select class="input font-mono text-xs" {value} onchange={(e) => { set(e.currentTarget.value); onchange(); }}>
    <option value="">{none}</option>
    {#each paths as p (p)}<option value={p}>{p}</option>{/each}
    {#if value && !paths.includes(value)}<option {value}>{value}</option>{/if}
  </select></label>
{/snippet}

{#if cell.sink}
  {@const sink = cell.sink}
  <div class="space-y-3 border-t border-line-soft bg-panel px-3 py-3 text-xs">
    {@render title(t('notebook.httpSink'), t('notebook.sinkHint'))}
    <fieldset {disabled} class="space-y-3">
      <div class="grid items-end gap-3 sm:grid-cols-2 lg:grid-cols-[minmax(0,1fr)_minmax(0,1fr)_7rem_minmax(0,2fr)]">
        <label class={field}>{t('notebook.sinkFrom')}<select class="input font-mono text-xs" value={sink.given ? programRows : (sink.from ?? '')} onchange={(e) => setFrom(e.currentTarget.value)}>
          <option value="">{t('notebook.sinkFromQuery')}</option>
          <option value={programRows}>{t('notebook.sinkGiven')}</option>
          {#each paths as p (p)}<option value={p}>{p}</option>{/each}
          {#if sink.from && !paths.includes(sink.from)}<option value={sink.from}>{sink.from}</option>{/if}
        </select></label>
        <label class={field}>{t('notebook.httpTarget')}<select class="input text-xs" bind:value={sink.connection_id} onchange={onchange}><option value="">{t('notebook.chooseConnection')}</option>{#each httpConnections().filter((c) => !c.read_only || c.id === sink.connection_id) as c (c.id)}<option value={c.id}>{c.name}{c.production ? ` (${t('conn.prodShort')})` : ''}</option>{/each}</select></label>
        <label class={field}>{t('notebook.method')}<select class="input text-xs" bind:value={sink.method} onchange={onchange}>{#each ['POST', 'PUT', 'PATCH', 'DELETE'] as m (m)}<option>{m}</option>{/each}</select></label>
        <label class={field}>{t('notebook.httpPath')}<input class="input font-mono text-xs" bind:value={sink.path} oninput={onchange} placeholder={'/v1/items/{{ .data.namespace }}/import'} /></label>
      </div>
      <div class="flex flex-wrap items-end gap-3">
        <label class={field}>{t('notebook.format')}<select class="input text-xs" value={sink.format ?? ''} onchange={(e) => setFormat(e.currentTarget.value)}><option value="">JSON</option><option value="csv">CSV</option></select></label>
        {#if sink.format === 'csv'}<label class="{field} flex-1">{t('notebook.csvColumns')}<input class="input font-mono text-xs" value={sink.columns?.join(', ') ?? ''} placeholder="id, name" onchange={(e) => { const list = e.currentTarget.value.split(',').map((x) => x.trim()).filter(Boolean); sink.columns = list.length ? list : undefined; onchange(); }} /></label>{/if}
      </div>
      {#if sink.format !== 'csv'}<label class={field}>{t('notebook.httpBody')}<textarea class="input min-h-20 p-2 font-mono text-xs" spellcheck="false" bind:value={sink.body} oninput={onchange} placeholder={'{"dry_run": {{ .data.dry_run }}, "nodes": {{ .rows | json }}}'}></textarea></label>{/if}
      <div class="grid items-start gap-3 sm:grid-cols-2 lg:grid-cols-[7rem_minmax(0,1fr)_minmax(0,1fr)_minmax(0,2fr)]">
        <label class={field}>{t('notebook.batch')}<input class="input text-xs tabular-nums" type="number" min="1" max={sink.format === 'csv' ? 1000000 : 10000} bind:value={sink.batch} oninput={onchange} /></label>
        <label class={field}>{t('notebook.groupBy')}<input class="input font-mono text-xs" value={sink.group_by ?? ''} oninput={(e) => { sink.group_by = e.currentTarget.value.trim() || undefined; onchange(); }} /></label>
        <label class={field}>{t('notebook.nullValues')}<input class="input font-mono text-xs {nullError ? 'border-danger' : ''}" aria-invalid={nullError} value={nullText(sink.null_values)} placeholder={'["", "null"]'} onchange={(e) => setNulls(e.currentTarget.value)} /></label>
        {@render headers(sink)}
      </div>
      <label class={field} title={t('notebook.sinkAnswerHint')}>{t('notebook.sinkAnswer')}<input class="input font-mono text-xs" value={sink.answer?.join(', ') ?? ''} placeholder="payload.nodes, payload.errors" onchange={(e) => { const list = e.currentTarget.value.split(',').map((x) => x.trim()).filter(Boolean); sink.answer = list.length ? list : undefined; onchange(); }} /></label>
      <label class="flex items-center gap-1.5"><input type="checkbox" checked={!!sink.continue_on_error} onchange={(e) => { sink.continue_on_error = e.currentTarget.checked || undefined; onchange(); }} />{t('notebook.continueOnError')}</label>
      <p class="hint">{t('notebook.sinkHint')}</p>
    </fieldset>
  </div>
{:else if cell.request}
  {@const request = cell.request}
  <div class="space-y-3 border-t border-line-soft bg-panel px-3 py-3 text-xs">
    {@render title(t('notebook.httpSource'), t('notebook.sourceHint'))}
    <fieldset {disabled} class="space-y-3">
    <div class="grid items-start gap-3 sm:grid-cols-3">
      <label class={field}>{t('notebook.httpPath')}<input class="input font-mono text-xs" bind:value={request.path} oninput={onchange} placeholder={'/v1/items/{{ .data.namespace }}'} /></label>
      <label class={field}>{t('notebook.sourceRows')}<input class="input font-mono text-xs" disabled={!!request.format} value={request.rows ?? ''} oninput={(e) => { request.rows = e.currentTarget.value.trim() || undefined; onchange(); }} placeholder="data.items" /></label>
      {@render headers(request)}
    </div>
    <label class="{field} max-w-40">{t('notebook.format')}<select class="input text-xs" value={request.format ?? ''} onchange={(e) => { request.format = e.currentTarget.value === 'csv' ? 'csv' : undefined; if (request.format) request.rows = request.paging = request.total = undefined; onchange(); }}><option value="">JSON</option><option value="csv">CSV</option></select></label>
    {#if !request.format}
    <div class="grid items-start gap-3 sm:grid-cols-2 lg:grid-cols-4">
      <label class={field}>{t('notebook.paging')}<select class="input text-xs" value={request.paging?.type ?? ''} onchange={(e) => setPaging(e.currentTarget.value)}>
        <option value="">{t('notebook.pagingNone')}</option>
        {#each pagingTypes as p (p)}<option value={p}>{t(`notebook.pagingType.${p}`)}</option>{/each}
      </select></label>
      {#if request.paging}
        {@const paging = request.paging}
        {#if paging.type === 'next' || paging.type === 'cursor'}
          <label class={field}>{t('notebook.pagingPath')}<input class="input font-mono text-xs" bind:value={paging.path} oninput={onchange} placeholder={paging.type === 'next' ? 'links.next' : 'meta.next_cursor'} /></label>
        {/if}
        {#if paging.type === 'cursor' || paging.type === 'page' || paging.type === 'offset'}
          <label class={field}>{t('notebook.pagingParam')}<input class="input font-mono text-xs" bind:value={paging.param} oninput={onchange} /></label>
        {/if}
        {#if paging.type === 'page' || paging.type === 'offset'}
          <label class={field}>{t('notebook.pagingStart')}<input class="input text-xs tabular-nums" type="number" min="0" value={paging.start} oninput={(e) => { paging.start = count(e.currentTarget.value) ?? 0; onchange(); }} /></label>
        {/if}
      {/if}
      <label class={field}>{t('notebook.sourceTotal')}<input class="input font-mono text-xs" value={request.total ?? ''} oninput={(e) => { request.total = e.currentTarget.value.trim() || undefined; onchange(); }} placeholder="meta.total" /></label>
    </div>
    {#if !request.paging && !request.total}<p class="text-warn">{t('notebook.pagingWarn')}</p>{/if}
    {/if}
    </fieldset>
    <p class="hint">{t('notebook.sourceHint')}</p>
  </div>
{:else if cell.compare}
  {@const compare = cell.compare}
  <div class="space-y-3 border-t border-line-soft bg-panel px-3 py-3 text-xs">
    {@render title(t('notebook.compare'), t('notebook.compareHint'))}
    <fieldset {disabled} class="space-y-3">
      <div class="grid items-end gap-3 sm:grid-cols-3">
        {@render cellSelect(compare.left, t('notebook.compareLeft'), (v) => (compare.left = v), '—')}
        {@render cellSelect(compare.right, t('notebook.compareRight'), (v) => (compare.right = v), '—')}
        <label class={field}>{t('notebook.compareKeys')}<input class="input font-mono text-xs" value={compare.keys.join(', ')} placeholder="level, node" onchange={(e) => { compare.keys = e.currentTarget.value.split(',').map((x) => x.trim()).filter(Boolean); onchange(); }} /></label>
      </div>
      <label class="flex items-center gap-1.5"><input type="checkbox" checked={!!compare.allow_empty} onchange={(e) => { compare.allow_empty = e.currentTarget.checked || undefined; onchange(); }} />{t('notebook.compareAllowEmpty')}</label>
    </fieldset>
    <p class="hint">{t('notebook.compareHint')}</p>
  </div>
{:else if cell.check}
  {@const check = cell.check}
  <div class="space-y-3 border-t border-line-soft bg-panel px-3 py-3 text-xs">
    {@render title(t('notebook.check'), t('notebook.checkHint'))}
    <fieldset {disabled} class="grid items-end gap-3 sm:grid-cols-2 lg:grid-cols-[minmax(0,1fr)_8rem_8rem_minmax(0,2fr)]">
      {@render cellSelect(check.from, t('notebook.compareLeft'), (v) => (check.from = v), '—')}
      <label class={field}>{t('notebook.checkMin')}<input class="input text-xs tabular-nums" type="number" min="0" value={check.min ?? ''} oninput={(e) => { check.min = count(e.currentTarget.value); onchange(); }} /></label>
      <label class={field}>{t('notebook.checkMax')}<input class="input text-xs tabular-nums" type="number" min="0" value={check.max ?? ''} oninput={(e) => { check.max = count(e.currentTarget.value); onchange(); }} /></label>
      <label class={field}>{t('notebook.checkMessage')}<input class="input text-xs" maxlength="500" value={check.message ?? ''} oninput={(e) => { check.message = e.currentTarget.value || undefined; onchange(); }} /></label>
    </fieldset>
    <p class="hint">{t('notebook.checkHint')}</p>
  </div>
{/if}
