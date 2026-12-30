<script lang="ts">
  import { RefreshCw } from '@lucide/svelte';
  import * as nb from '@/lib/api/notebooks';
  import { fmtDateTime, t } from '@/lib/i18n/index.svelte';
  import { errorMessage, toast } from '@/lib/stores/toast.svelte';

  // What the programs of a notebook remember between runs, as JSON.
  let { id }: { id: string } = $props();
  let saved = $state<nb.NotebookState | null>(null);
  let text = $state('');
  let error = $state('');
  let busy = $state(false);
  const show = (s: nb.NotebookState) => { saved = s; text = JSON.stringify(s.values, null, 2); };

  async function load(note = id) {
    busy = true; error = '';
    try { const s = await nb.getNotebookState(note); if (note === id) show(s); } catch (e) { error = errorMessage(e); } finally { busy = false; }
  }
  $effect(() => { void load(id); });

  async function save() {
    if (!saved) return;
    let values: unknown;
    try { values = JSON.parse(text.trim() || '{}'); } catch { error = t('notebook.invalidJSON'); return; }
    if (!values || typeof values !== 'object' || Array.isArray(values)) { error = t('notebook.invalidObject'); return; }
    busy = true; error = '';
    try { show(await nb.setNotebookState(id, values as Record<string, unknown>, saved.version)); toast(t('notebook.stateSaved'), 'success'); } catch (e) { error = errorMessage(e); } finally { busy = false; }
  }
</script>

<div class="flex flex-col gap-2 border-t border-line pt-4 text-xs">
  <div class="flex items-center gap-2">
    <label for="notebook-state">{t('notebook.state')}</label>
    {#if saved?.updated_at}<span class="text-faint">{fmtDateTime(saved.updated_at)}</span>{/if}
    <button class="icon-btn" disabled={busy} onclick={() => load()} title={t('common.refresh')} aria-label={t('common.refresh')}><RefreshCw size={13} /></button>
  </div>
  <p class="text-muted">{t('notebook.stateHint')}</p>
  <textarea id="notebook-state" class="input h-32 w-full p-2 font-mono" spellcheck="false" bind:value={text} disabled={!saved}></textarea>
  {#if error}<p class="text-danger" role="alert">{error}</p>{/if}
  <div><button class="btn-outline" disabled={busy || !saved || text === JSON.stringify(saved.values, null, 2)} onclick={save}>{t('notebook.stateSave')}</button></div>
</div>
