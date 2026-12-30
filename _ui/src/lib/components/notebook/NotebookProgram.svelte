<script lang="ts">
  import { Info } from '@lucide/svelte';
  import type { NotebookCell } from '@/lib/api/notebooks';
  import { session } from '@/lib/stores/session.svelte';
  import { t } from '@/lib/i18n/index.svelte';

  // What a program may reach: the cells whose rows it reads, those it may
  // run and email. others are the notebook's other cells.
  let { cell, others, onchange, disabled = false }: { cell: NotebookCell; others: NotebookCell[]; onchange: () => void; disabled?: boolean } = $props();

  const readable = $derived(others.filter((c) => !c.write && !c.program));
  const callable = $derived(others.filter((c) => !c.program));
  const toggled = (list: string[], path: string, on: boolean) => (on ? [...list, path] : list.filter((p) => p !== path));

  function setCall(c: NotebookCell, on: boolean) {
    if (!cell.program) return;
    const calls = toggled(cell.program.calls ?? [], c.path, on);
    cell.program.calls = calls.length ? calls : undefined;
    // A cell that writes would otherwise run twice: with the notebook and
    // from the program.
    if (on && c.write) c.manual = true;
    onchange();
  }
</script>

{#if cell.program}
  {@const program = cell.program}
  <div class="space-y-3 border-t border-line-soft bg-panel px-3 py-3 text-xs">
    <div class="flex items-center gap-1.5 font-medium text-fg-2">{t('notebook.program')}<span class="flex cursor-help text-faint" title={t('notebook.programHint')}><Info size={13} /></span></div>
    {#if !session.user?.notebook_programs}<p class="text-warn">{t('notebook.programOff')}</p>{/if}
    <fieldset {disabled} class="grid gap-3 sm:grid-cols-2">
      <div class="space-y-1">
        <p class="text-fg-2">{t('notebook.programReads')}</p>
        <div class="flex flex-wrap gap-x-4 gap-y-1">
          {#each readable as c (c.id)}
            <label class="flex items-center gap-1.5 font-mono"><input type="checkbox" checked={cell.dependencies.includes(c.path)} onchange={(e) => { cell.dependencies = toggled(cell.dependencies, c.path, e.currentTarget.checked); onchange(); }} />{c.path}</label>
          {:else}<span class="text-faint">—</span>{/each}
        </div>
      </div>
      <div class="space-y-1">
        <p class="text-fg-2">{t('notebook.programCalls')}</p>
        <div class="flex flex-wrap gap-x-4 gap-y-1">
          {#each callable as c (c.id)}
            <label class="flex items-center gap-1.5 font-mono"><input type="checkbox" checked={!!program.calls?.includes(c.path)} onchange={(e) => setCall(c, e.currentTarget.checked)} />{c.path}</label>
          {:else}<span class="text-faint">—</span>{/each}
        </div>
      </div>
      <label class="flex items-center gap-1.5"><input type="checkbox" checked={!!program.email} onchange={(e) => { program.email = e.currentTarget.checked || undefined; onchange(); }} />{t('notebook.programEmail')}</label>
    </fieldset>
    <p class="hint">{t('notebook.programHint')}</p>
  </div>
{/if}
