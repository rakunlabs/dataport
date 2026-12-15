<script lang="ts">
  import { onMount } from 'svelte';
  import { Plus, RefreshCw, Play, Pencil, Trash2, CalendarClock } from '@lucide/svelte';
  import * as nb from '@/lib/api/notebooks';
  import type { Notebook, NotebookSchedule, NotebookScheduleRequest } from '@/lib/api/notebooks';
  import Modal from '@/lib/components/ui/Modal.svelte';
  import { openNotebook } from '@/lib/stores/workspace.svelte';
  import { session } from '@/lib/stores/session.svelte';
  import { fmtDateTime, t } from '@/lib/i18n/index.svelte';
  import { errorMessage, toast } from '@/lib/stores/toast.svelte';

  let { notes, filter }: { notes: Notebook[]; filter: string } = $props();

  let list = $state<NotebookSchedule[]>([]);
  let loading = $state(true);
  let error = $state('');
  const isAdmin = $derived(session.user?.role === 'admin');
  const filtered = $derived(list.filter((s) => `${s.name} ${s.notebook_name} ${s.cron_spec}`.toLowerCase().includes(filter.toLowerCase())));
  // Only notebooks the user may run can be scheduled.
  const runnable = $derived(notes.filter((n) => n.permission !== 'view'));

  // editing is the schedule being edited, or null for a new one; the form
  // is shown while open.
  let open = $state(false);
  let editing = $state<NotebookSchedule | null>(null);
  let form = $state<NotebookScheduleRequest>({ notebook_id: '', name: '', cron_spec: '0 6 * * *', enabled: true, published: true, inputs: {} });
  let inputsText = $state('{}');
  let formError = $state('');
  let saving = $state(false);

  async function load() {
    loading = true; error = '';
    try { list = await nb.listNotebookSchedules(); } catch (e) { error = errorMessage(e); }
    finally { loading = false; }
  }
  onMount(() => {
    void load();
    // A started run's status changes on its own.
    const timer = setInterval(() => { if (!document.hidden && list.some((s) => s.last_run_status === 'running')) void load(); }, 3000);
    return () => clearInterval(timer);
  });

  function edit(s: NotebookSchedule | null) {
    editing = s;
    form = s
      ? { notebook_id: s.notebook_id, name: s.name, cron_spec: s.cron_spec, enabled: s.enabled, published: s.published, inputs: s.inputs }
      : { notebook_id: runnable[0]?.id ?? '', name: '', cron_spec: '0 6 * * *', enabled: true, published: true, inputs: {} };
    inputsText = JSON.stringify(form.inputs ?? {}, null, 2);
    formError = '';
    open = true;
  }

  async function save() {
    formError = '';
    let inputs: unknown;
    try { inputs = JSON.parse(inputsText.trim() || '{}'); } catch { formError = t('notebook.invalidJSON'); return; }
    if (!inputs || typeof inputs !== 'object' || Array.isArray(inputs)) { formError = t('notebook.invalidObject'); return; }
    saving = true;
    try {
      const body = { ...form, inputs: inputs as Record<string, unknown> };
      const saved = editing ? await nb.updateNotebookSchedule(editing.id, body) : await nb.createNotebookSchedule(body);
      list = editing ? list.map((s) => (s.id === saved.id ? saved : s)) : [...list, saved];
      open = false;
    } catch (e) { formError = errorMessage(e); }
    finally { saving = false; }
  }

  async function toggle(s: NotebookSchedule) {
    try {
      const saved = await nb.updateNotebookSchedule(s.id, { notebook_id: s.notebook_id, name: s.name, cron_spec: s.cron_spec, enabled: !s.enabled, published: s.published, inputs: s.inputs });
      list = list.map((x) => (x.id === saved.id ? saved : x));
    } catch (e) { toast(errorMessage(e), 'error'); }
  }

  async function runNow(s: NotebookSchedule) {
    try {
      const saved = await nb.runNotebookSchedule(s.id);
      list = list.map((x) => (x.id === saved.id ? saved : x));
      toast(t('schedule.started'), 'info');
    } catch (e) { toast(errorMessage(e), 'error'); await load(); }
  }

  async function remove(s: NotebookSchedule) {
    if (!confirm(t('schedule.deleteConfirm', { name: s.name }))) return;
    try { await nb.deleteNotebookSchedule(s.id); list = list.filter((x) => x.id !== s.id); } catch (e) { toast(errorMessage(e), 'error'); }
  }

  function status(s: NotebookSchedule): { text: string; danger: boolean } {
    if (s.last_error) return { text: s.last_error, danger: true };
    if (!s.last_run_at) return { text: t('schedule.never'), danger: false };
    const st = s.last_run_status;
    if (!st) return { text: fmtDateTime(s.last_run_at), danger: false };
    return { text: `${t(`notebook.${st}`)} · ${fmtDateTime(s.last_run_at)}`, danger: st === 'failed' || st === 'confirmation_required' };
  }
</script>

<div class="toolbar">
  <p class="min-w-0 flex-1 truncate text-xs text-muted">{t('schedule.hint')}</p>
  <button class="icon-btn" onclick={load} disabled={loading} title={t('common.refresh')} aria-label={t('common.refresh')}><RefreshCw size={14} /></button>
  <button class="btn-primary" onclick={() => edit(null)} disabled={!runnable.length}><Plus size={14} />{t('schedule.new')}</button>
</div>
{#if error}
  <div class="m-4 text-sm text-danger" role="alert">{error}<button class="btn ml-2" onclick={load}>{t('notebook.retry')}</button></div>
{:else if loading && !list.length}
  <p class="p-4 text-sm text-muted">{t('common.loading')}</p>
{:else if !list.length}
  <div class="flex flex-1 items-center justify-center p-6"><div class="max-w-md"><h2 class="text-sm font-semibold">{t('schedule.empty')}</h2><p class="mt-2 text-sm text-muted">{t('schedule.emptyHint')}</p>{#if runnable.length}<button class="btn-primary mt-4" onclick={() => edit(null)}><Plus size={14} />{t('schedule.new')}</button>{/if}</div></div>
{:else}
  <div class="min-h-0 flex-1 overflow-auto">
    <table class="w-full text-left text-sm">
      <thead class="sticky top-0 bg-panel text-xs text-muted">
        <tr>
          <th class="px-4 py-2">{t('schedule.enabled')}</th>
          <th class="px-4 py-2">{t('notebook.name')}</th>
          <th class="px-4 py-2">{t('schedule.notebook')}</th>
          <th class="px-4 py-2">{t('schedule.cron')}</th>
          <th class="px-4 py-2">{t('notebook.version')}</th>
          <th class="px-4 py-2">{t('schedule.nextRun')}</th>
          <th class="px-4 py-2">{t('schedule.lastRun')}</th>
          {#if isAdmin}<th class="px-4 py-2">{t('schedule.runsAs')}</th>{/if}
          <th class="px-4 py-2"><span class="sr-only">{t('schedule.actions')}</span></th>
        </tr>
      </thead>
      <tbody>
        {#each filtered as s (s.id)}
          {@const st = status(s)}
          <tr class="border-b border-line-soft hover:bg-hover">
            <td class="px-4 py-2"><input type="checkbox" checked={s.enabled} onchange={() => toggle(s)} aria-label={t('schedule.enabled')} /></td>
            <td class="px-4 py-2 font-medium">{s.name}</td>
            <td class="px-4 py-2"><button class="text-left hover:underline" onclick={() => openNotebook(s.notebook_id)}>{s.notebook_name}</button></td>
            <td class="px-4 py-2 font-mono text-xs">{s.cron_spec}</td>
            <td class="px-4 py-2 text-xs">{s.published ? t('schedule.published') : t('schedule.draft')}</td>
            <td class="px-4 py-2 text-xs text-muted">{s.enabled && s.next_run ? fmtDateTime(s.next_run) : t('schedule.off')}</td>
            <td class="max-w-72 truncate px-4 py-2 text-xs {st.danger ? 'text-danger' : 'text-muted'}" title={st.text}>{st.text}</td>
            {#if isAdmin}<td class="px-4 py-2 text-xs text-muted">{s.username}</td>{/if}
            <td class="px-2 py-1">
              <div class="flex justify-end gap-1">
                <button class="icon-btn" onclick={() => runNow(s)} title={t('schedule.runNow')} aria-label={t('schedule.runNow')}><Play size={14} /></button>
                <button class="icon-btn" onclick={() => edit(s)} title={t('schedule.edit')} aria-label={t('schedule.edit')}><Pencil size={14} /></button>
                <button class="icon-btn text-danger" onclick={() => remove(s)} title={t('schedule.delete')} aria-label={t('schedule.delete')}><Trash2 size={14} /></button>
              </div>
            </td>
          </tr>
        {/each}
      </tbody>
    </table>
  </div>
{/if}

{#if open}
  <Modal title={editing ? t('schedule.edit') : t('schedule.new')} onclose={() => (open = false)} width="max-w-lg">
    <form id="schedule-form" class="flex flex-col gap-3 text-sm" onsubmit={(e) => { e.preventDefault(); void save(); }}>
      <label class="flex flex-col gap-1"><span class="label">{t('notebook.name')}</span><input class="input" maxlength="200" required bind:value={form.name} /></label>
      <label class="flex flex-col gap-1"><span class="label">{t('schedule.notebook')}</span>
        <select class="input" required bind:value={form.notebook_id}>
          {#each runnable as n (n.id)}<option value={n.id}>{n.name}</option>{/each}
          {#if editing && !runnable.some((n) => n.id === editing?.notebook_id)}<option value={editing.notebook_id}>{editing.notebook_name}</option>{/if}
        </select>
      </label>
      <label class="flex flex-col gap-1"><span class="label">{t('schedule.cron')}</span><input class="input font-mono" maxlength="256" required placeholder="0 6 * * *" bind:value={form.cron_spec} aria-describedby="schedule-cron-hint" /></label>
      <p id="schedule-cron-hint" class="-mt-1 text-xs text-muted">{t('schedule.cronHint')}</p>
      <label class="flex items-center gap-1.5"><input type="checkbox" bind:checked={form.enabled} />{t('schedule.enabled')}</label>
      <label class="flex items-center gap-1.5"><input type="checkbox" bind:checked={form.published} />{t('schedule.usePublished')}</label>
      <label class="flex flex-col gap-1"><span class="label">{t('schedule.inputs')}</span><textarea class="input h-28 p-2 font-mono text-xs" spellcheck="false" bind:value={inputsText}></textarea></label>
      <p class="flex gap-1.5 text-xs text-muted"><CalendarClock size={13} class="mt-0.5 shrink-0" />{t('schedule.unattended')}</p>
      {#if formError}<p class="text-xs text-danger" role="alert">{formError}</p>{/if}
    </form>
    {#snippet footer()}
      <button class="btn" onclick={() => (open = false)}>{t('common.cancel')}</button>
      <button class="btn-primary" type="submit" form="schedule-form" disabled={saving}>{t('common.save')}</button>
    {/snippet}
  </Modal>
{/if}
