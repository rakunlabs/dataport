<script lang="ts">
  import { Plus, Trash2, Info, ChevronDown, ChevronRight } from '@lucide/svelte';
  import type { NotebookCell } from '@/lib/api/notebooks';
  import { notebookConnections } from '@/lib/stores/workspace.svelte';
  import { session } from '@/lib/stores/session.svelte';
  import { t } from '@/lib/i18n/index.svelte';
  // onsource runs once the rows come from elsewhere.
  let { cell, onchange, onsource, disabled = false }: { cell: NotebookCell; onchange: () => void; onsource: () => void; disabled?: boolean } = $props();
  function setGiven(given: boolean) {
    if (!cell.transfer) return;
    cell.transfer.given = given || undefined;
    if (given) cell.manual = true;
    onsource();
  }
  let mappingsOpen = $state(false);
  // Skipping rows needs savepoints, which these targets have.
  const savepoints = new Set(['postgres', 'mysql', 'mariadb', 'sqlite']);
  const target = $derived(notebookConnections().find((c) => c.id === cell.transfer?.connection_id));
  const fileDb = (type?: string) => type === 'sqlite' || type === 'duckdb';
  // Every error text in one list: the first one is kept in skip_error for
  // older servers and exports.
  function texts() {
    const tr = cell.transfer;
    return tr ? [tr.skip_error, ...(tr.skip_errors ?? [])].filter((x) => x.trim()) : [];
  }
  function setTexts(list: string[]) {
    const tr = cell.transfer;
    if (!tr) return;
    const clean = list.map((x) => x.trim()).filter(Boolean);
    tr.skip_error = clean[0] ?? '';
    tr.skip_errors = clean.slice(1);
    onchange();
  }
  let newText = $state('');
  function addText() {
    if (!newText.trim()) return;
    setTexts([...texts(), newText]);
    newText = '';
  }
</script>

{#if cell.transfer}
  {@const tr = cell.transfer}
  <div class="space-y-3 border-t border-line-soft bg-panel px-3 py-3 text-xs">
    <div class="flex items-center gap-1.5 font-medium text-fg-2">
      {t('notebook.transfer')}
      <span class="flex cursor-help text-faint" title={t('notebook.transferHint')}><Info size={13} /></span>
    </div>
    <fieldset {disabled} class="space-y-3">
    {#if session.user?.notebook_programs || tr.given}
      <label class="flex max-w-72 flex-col gap-1 text-fg-2">{t('notebook.transferRows')}<select class="input text-xs" value={tr.given ? 'program' : ''} onchange={(e) => setGiven(e.currentTarget.value === 'program')}><option value="">{t('notebook.sinkFromQuery')}</option><option value="program">{t('notebook.sinkGiven')}</option></select></label>
    {/if}
    <div class="grid items-end gap-3 sm:grid-cols-2 lg:grid-cols-[minmax(0,1.4fr)_minmax(0,1fr)_minmax(0,1.2fr)_6rem]">
      <label class="flex flex-col gap-1 text-fg-2">{t('notebook.target')}<select class="input text-xs" bind:value={tr.connection_id} onchange={onchange}><option value="">{t('notebook.chooseConnection')}</option>{#each notebookConnections().filter((c) => !c.read_only && (c.id !== cell.connection_id || !fileDb(c.db_type))) as c}<option value={c.id}>{c.name}{c.production ? ` (${t('conn.prodShort')})` : ''}{c.id === cell.connection_id ? ` (${t('notebook.sameConnection')})` : ''}</option>{/each}</select></label>
      <label class="flex flex-col gap-1 text-fg-2">{t('notebook.schema')}<input class="input font-mono text-xs" bind:value={tr.schema} oninput={onchange} /></label>
      <label class="flex flex-col gap-1 text-fg-2">{t('notebook.table')}<input class="input font-mono text-xs" bind:value={tr.table} oninput={onchange} /></label>
      <label class="flex flex-col gap-1 text-fg-2">{t('notebook.batch')}<input class="input text-xs tabular-nums" type="number" min="1" max="500" bind:value={tr.batch} oninput={onchange} /></label>
    </div>
    <label class="flex h-7 items-center gap-1.5"><input type="checkbox" bind:checked={tr.wipe} onchange={onchange} /><span class={tr.wipe ? 'text-danger' : ''}>{t('notebook.wipe')}</span></label>
    {#if tr.given}<p class="hint">{t('notebook.transferGivenHint')}</p>{/if}
    <div class="space-y-2 rounded-md border border-line bg-bg p-2">
      <div class="flex flex-wrap items-center gap-x-4 gap-y-1.5">
        <span class="font-medium text-fg-2">{t('notebook.skipRows')}</span>
        <label class="flex items-center gap-1.5"><input type="radio" name="skip-{cell.id}" checked={!tr.skip_all} onchange={() => { tr.skip_all = false; onchange(); }} />{t('notebook.skipMatching')}</label>
        <label class="flex items-center gap-1.5"><input type="radio" name="skip-{cell.id}" checked={!!tr.skip_all} onchange={() => { tr.skip_all = true; onchange(); }} />{t('notebook.skipAll')}</label>
        <label class="ml-auto flex items-center gap-1.5 text-fg-2">{t('notebook.maxSkipped')}<input class="input h-6 w-20 text-xs tabular-nums" type="number" min="0" placeholder="∞" value={tr.max_skipped || ''} oninput={(e) => { tr.max_skipped = Math.max(0, Number(e.currentTarget.value) || 0); onchange(); }} /></label>
      </div>
      {#if !tr.skip_all}
        <div class="flex flex-wrap items-center gap-1.5">
          {#each texts() as text, i (i)}
            <span class="chip max-w-72 font-mono" title={text}><span class="truncate">{text}</span><button type="button" class="text-faint hover:text-danger" onclick={() => setTexts(texts().filter((_, j) => j !== i))} aria-label={t('common.delete')}><Trash2 size={11} /></button></span>
          {/each}
          <input class="input h-6 w-56 font-mono text-xs" bind:value={newText} placeholder={t('notebook.skipErrorPlaceholder')} aria-label={t('notebook.skipError')} onkeydown={(e) => { if (e.key === 'Enter') { e.preventDefault(); addText(); } }} />
          <button type="button" class="btn h-6 text-xs" disabled={!newText.trim()} onclick={addText}><Plus size={12} />{t('common.add')}</button>
        </div>
      {/if}
      <p class="hint">{tr.skip_all ? t('notebook.skipAllHint') : t('notebook.skipHint')}</p>
      {#if (tr.skip_all || texts().length) && target && !savepoints.has(target.db_type)}<p class="text-warn">{t('notebook.skipUnsupported')}</p>{/if}
    </div>
    </fieldset>
    <div class="rounded-md border border-line bg-bg">
      <button type="button" class="flex h-7 w-full items-center gap-1.5 px-2 text-left text-fg-2 hover:text-fg" onclick={() => (mappingsOpen = !mappingsOpen)} aria-expanded={mappingsOpen}>
        {#if mappingsOpen}<ChevronDown size={12} />{:else}<ChevronRight size={12} />{/if}
        {t('notebook.mappings')}<span class="chip">{tr.mappings.length}</span>
      </button>
      {#if mappingsOpen}
        <fieldset {disabled} class="overflow-x-auto border-t border-line-soft">
          {#if tr.mappings.length}
            <table class="w-full min-w-[54rem] text-xs">
              <thead class="text-left text-muted">
                <tr>
                  <th class="px-2 py-1.5 font-normal">{t('notebook.sourceColumn')}</th>
                  <th class="px-2 py-1.5 font-normal" title={t('notebook.sourceTypeHint')}>{t('notebook.sourceType')}</th>
                  <th class="px-2 py-1.5 font-normal">{t('notebook.targetColumn')}</th>
                  <th class="px-2 py-1.5 font-normal">{t('notebook.type')}</th>
                  <th class="px-2 py-1.5 font-normal">{t('notebook.transform')}</th>
                  <th class="px-2 py-1.5 font-normal">{t('notebook.encoding')}</th>
                  <th class="px-2 py-1.5 font-normal">{t('notebook.nullable')}</th>
                  <th class="w-8"></th>
                </tr>
              </thead>
              <tbody>
                {#each tr.mappings as m, i}
                  <tr class="border-t border-line-soft">
                    <td class="px-2 py-1"><input class="input font-mono text-xs" bind:value={m.source} oninput={onchange} aria-label={t('notebook.sourceColumn')} /></td>
                    <td class="px-2 py-1"><select class="input text-xs" bind:value={m.source_type} onchange={onchange} aria-label={t('notebook.sourceType')}><option value={undefined}>{t('notebook.keepType')}</option><option value="string">string</option><option value="number">number</option><option value="date">date</option></select></td>
                    <td class="px-2 py-1"><input class="input font-mono text-xs" bind:value={m.target} oninput={onchange} aria-label={t('notebook.targetColumn')} /></td>
                    <td class="px-2 py-1"><select class="input text-xs" bind:value={m.type} onchange={onchange} aria-label={t('notebook.type')}><option value="">{t('notebook.keepType')}</option><option>string</option><option>number</option><option>date</option></select></td>
                    <td class="px-2 py-1"><input class="input font-mono text-xs" bind:value={m.template} oninput={onchange} aria-label={t('notebook.transform')} placeholder={'{{ . | upper }}'} /></td>
                    <td class="px-2 py-1"><select class="input text-xs" bind:value={m.encoding} onchange={onchange} aria-label={t('notebook.encoding')}><option value="">UTF-8</option><option>ISO-8859-1</option></select></td>
                    <td class="px-2 py-1 text-center"><input type="checkbox" bind:checked={m.nullable} onchange={onchange} aria-label={t('notebook.nullable')} /></td>
                    <td class="px-1 py-1"><button type="button" class="icon-btn size-6" onclick={() => { tr.mappings.splice(i, 1); onchange(); }} title={t('common.delete')} aria-label={t('common.delete')}><Trash2 size={13} /></button></td>
                  </tr>
                {/each}
              </tbody>
            </table>
          {/if}
          <div class="p-1.5"><button type="button" class="btn h-6 text-xs" onclick={() => { tr.mappings.push({ source: '', target: '', type: '', nullable: true, template: '', encoding: '' }); onchange(); }}><Plus size={12} />{t('common.add')}</button></div>
        </fieldset>
      {/if}
    </div>
  </div>
{/if}
