<script lang="ts">
  import { onMount } from 'svelte';
  import { Plus, RefreshCw, Play, Pencil, Trash2, CalendarClock, ChevronDown, ChevronRight } from '@lucide/svelte';
  import * as nb from '@/lib/api/notebooks';
  import type { Notebook, NotebookSchedule, NotebookScheduleRequest, ScheduleMail } from '@/lib/api/notebooks';
  import { api } from '@/lib/api/client';
  import type { User } from '@/lib/api/types';
  import Modal from '@/lib/components/ui/Modal.svelte';
  import { openNotebook } from '@/lib/stores/workspace.svelte';
  import { session } from '@/lib/stores/session.svelte';
  import { fmtDateTime, i18n, t } from '@/lib/i18n/index.svelte';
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
  const standardMail = (): ScheduleMail => ({ success: false, subject: '', text: '', success_subject: '', success_text: '', html: false });
  const mailFields = '{{ .notebook.name }} {{ .schedule.name }} {{ .time }} {{ .run.status }} {{ .run.error }} {{ .run.duration_ms }} {{ .inputs.NAME }} {{ .url }}';
  const mailCells = '{{ range .run.cells }}{{ .path }}: {{ .status }}, {{ .rows }}\n{{ end }}';
  let mailOpen = $state(false);
  let testing = $state(false);
  let form = $state<NotebookScheduleRequest>({ notebook_id: '', name: '', cron_spec: '0 6 * * *', enabled: true, published: true, inputs: {}, run_as: '', run_as_version: 0, notify_emails: [], notify_mail: standardMail(), allow_every_row: false, retries: 0, retry_minutes: 5, alert_after_hours: 0 });
  let inputsText = $state('{}');
  let emailsText = $state('');
  // Admins may let a schedule run as a service user, for the published
  // version they approve.
  let serviceUsers = $state<User[]>([]);
  const approved = $derived(notes.find((n) => n.id === form.notebook_id)?.published_version ?? 0);
  const stale = $derived(!!form.run_as && form.run_as_version !== approved);
  function setRunAs(id: string) {
    form.run_as = id;
    form.run_as_version = id ? approved : 0;
    if (id) form.published = true;
  }
  let formError = $state('');
  let saving = $state(false);

  // The next times of the cron expression as it is written.
  let nextRuns = $state<string[]>([]);
  let cronError = $state('');
  $effect(() => {
    const cron = form.cron_spec.trim();
    if (!open || !cron) { nextRuns = []; cronError = ''; return; }
    const stop = new AbortController();
    const timer = setTimeout(async () => {
      try {
        const runs = await nb.nextScheduleRuns(cron, stop.signal);
        if (!stop.signal.aborted) { nextRuns = runs; cronError = ''; }
      } catch (e) {
        if (!stop.signal.aborted) { nextRuns = []; cronError = errorMessage(e); }
      }
    }, 300);
    return () => { clearTimeout(timer); stop.abort(); };
  });
  // A run is shown in the time zone of the schedule, and in the reader's own
  // too where that differs.
  const runFormat = { weekday: 'short', day: 'numeric', month: 'short', year: 'numeric', hour: '2-digit', minute: '2-digit' } as const;
  function runTime(run: string): { zone: string; own: string } {
    const [, wall, offset] = /^(.{19})(.*)$/.exec(run) ?? [];
    const at = new Date(run);
    const shown = new Date(`${wall}Z`);
    const same = shown.getTime() - at.getTime() === -at.getTimezoneOffset() * 60000;
    return {
      zone: `${shown.toLocaleString(i18n.locale, { ...runFormat, timeZone: 'UTC' })} (UTC${offset === 'Z' ? '' : offset})`,
      own: same ? '' : at.toLocaleString(i18n.locale, runFormat),
    };
  }

  async function load() {
    loading = true; error = '';
    try { list = await nb.listNotebookSchedules(); } catch (e) { error = errorMessage(e); }
    finally { loading = false; }
  }
  onMount(() => {
    void load();
    if (session.user?.role === 'admin') void api.get<User[]>('/admin/users').then((v) => (serviceUsers = v.filter((u) => u.service)), () => {});
    // A started run's status changes on its own.
    const timer = setInterval(() => { if (!document.hidden && list.some((s) => s.last_run_status === 'running')) void load(); }, 3000);
    return () => clearInterval(timer);
  });

  function edit(s: NotebookSchedule | null) {
    editing = s;
    form = s
      ? { notebook_id: s.notebook_id, name: s.name, cron_spec: s.cron_spec, enabled: s.enabled, published: s.published, inputs: s.inputs, run_as: s.run_as, run_as_version: s.run_as_version, notify_emails: s.notify_emails, notify_mail: { ...s.notify_mail }, allow_every_row: s.allow_every_row, retries: s.retries, retry_minutes: s.retry_minutes, alert_after_hours: s.alert_after_hours }
      : { notebook_id: runnable[0]?.id ?? '', name: '', cron_spec: '0 6 * * *', enabled: true, published: true, inputs: {}, run_as: '', run_as_version: 0, notify_emails: [], notify_mail: standardMail(), allow_every_row: false, retries: 0, retry_minutes: 5, alert_after_hours: 0 };
    emailsText = form.notify_emails.join(', ');
    inputsText = JSON.stringify(form.inputs ?? {}, null, 2);
    mailOpen = !!(form.notify_mail.subject || form.notify_mail.text || form.notify_mail.success_subject || form.notify_mail.success_text);
    formError = '';
    open = true;
  }

  function formBody(): NotebookScheduleRequest | undefined {
    formError = '';
    let inputs: unknown;
    try { inputs = JSON.parse(inputsText.trim() || '{}'); } catch { formError = t('notebook.invalidJSON'); return; }
    if (!inputs || typeof inputs !== 'object' || Array.isArray(inputs)) { formError = t('notebook.invalidObject'); return; }
    return { ...form, inputs: inputs as Record<string, unknown>, notify_emails: emailsText.split(/[,;\s]+/).filter(Boolean) };
  }

  async function save() {
    const body = formBody();
    if (!body) return;
    saving = true;
    try {
      const saved = editing ? await nb.updateNotebookSchedule(editing.id, body) : await nb.createNotebookSchedule(body);
      list = editing ? list.map((s) => (s.id === saved.id ? saved : s)) : [...list, saved];
      open = false;
    } catch (e) { formError = errorMessage(e); }
    finally { saving = false; }
  }

  async function testMail(success: boolean) {
    const body = formBody();
    if (!body) return;
    testing = true;
    try { await nb.testScheduleMail(body, success); toast(t('schedule.mailSent'), 'success'); } catch (e) { formError = errorMessage(e); }
    finally { testing = false; }
  }

  async function toggle(s: NotebookSchedule) {
    try {
      const saved = await nb.updateNotebookSchedule(s.id, { notebook_id: s.notebook_id, name: s.name, cron_spec: s.cron_spec, enabled: !s.enabled, published: s.published, inputs: s.inputs, run_as: s.run_as, run_as_version: s.run_as_version, notify_emails: s.notify_emails, notify_mail: { ...s.notify_mail }, allow_every_row: s.allow_every_row, retries: s.retries, retry_minutes: s.retry_minutes, alert_after_hours: s.alert_after_hours });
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
    return { text: `${t(`notebook.${st}`)} · ${fmtDateTime(s.last_run_at)}${s.retry_at ? ` · ${t('schedule.retryAt', { time: fmtDateTime(s.retry_at) })}` : ''}`, danger: st === 'failed' || st === 'confirmation_required' };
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
            <td class="max-w-72 truncate px-4 py-2 text-xs {st.danger ? 'text-danger' : 'text-muted'}" title={st.text}>{st.text}{#if s.last_success_at && st.danger}<span class="block text-muted">{t('schedule.lastSuccess', { time: fmtDateTime(s.last_success_at) })}</span>{/if}{#if s.overdue}<span class="block text-danger">{t('schedule.overdue', { hours: s.alert_after_hours })}</span>{/if}</td>
            {#if isAdmin}<td class="px-4 py-2 text-xs text-muted">{s.run_as ? s.run_as_name || '—' : s.username}{#if s.run_as && s.run_as_version !== s.published_version}<span class="block text-warn">{t('schedule.needsApproval')}</span>{/if}</td>{/if}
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
        <select class="input" required bind:value={form.notebook_id} onchange={() => form.run_as && setRunAs(form.run_as)}>
          {#each runnable as n (n.id)}<option value={n.id}>{n.name}</option>{/each}
          {#if editing && !runnable.some((n) => n.id === editing?.notebook_id)}<option value={editing.notebook_id}>{editing.notebook_name}</option>{/if}
        </select>
      </label>
      <label class="flex flex-col gap-1"><span class="label">{t('schedule.cron')}</span><input class="input font-mono" maxlength="256" required placeholder="0 6 * * *" bind:value={form.cron_spec} aria-describedby="schedule-cron-hint" /></label>
      <p id="schedule-cron-hint" class="-mt-1 text-xs text-muted">{t('schedule.cronHint')}</p>
      <div class="-mt-1 text-xs" aria-live="polite">
        {#if cronError}
          <p class="text-danger">{cronError}</p>
        {:else if nextRuns.length}
          <p class="text-fg-2">{t('schedule.nextRuns')}</p>
          <ol class="mt-1 space-y-0.5 text-muted tabular-nums">
            {#each nextRuns as run (run)}
              {@const at = runTime(run)}
              <li>{at.zone}{#if at.own}<span class="text-faint">{' · '}{t('schedule.yourTime', { time: at.own })}</span>{/if}</li>
            {/each}
          </ol>
        {/if}
      </div>
      <label class="flex items-center gap-1.5"><input type="checkbox" bind:checked={form.enabled} />{t('schedule.enabled')}</label>
      <label class="flex items-center gap-1.5"><input type="checkbox" bind:checked={form.published} disabled={!!form.run_as} />{t('schedule.usePublished')}</label>
      <label class="flex items-center gap-1.5"><input type="checkbox" bind:checked={form.allow_every_row} aria-describedby="schedule-every-row-hint" />{t('schedule.everyRow')}</label>
      <p id="schedule-every-row-hint" class="-mt-2 text-xs text-muted">{t('schedule.everyRowHint')}</p>
      <div class="flex flex-wrap items-center gap-2">
        <label class="flex items-center gap-1.5">{t('schedule.retries')}<input class="input w-16" type="number" min="0" max="10" required bind:value={form.retries} /></label>
        {#if form.retries > 0}<label class="flex items-center gap-1.5">{t('schedule.retryMinutes')}<input class="input w-20" type="number" min="1" max="1440" required bind:value={form.retry_minutes} /></label>{/if}
      </div>
      {#if form.retries > 0}<p class="-mt-1 text-xs text-muted">{t('schedule.retryHint')}</p>{/if}
      <label class="flex flex-wrap items-center gap-1.5">{t('schedule.alertAfter')}<input class="input w-20" type="number" min="0" max="8784" required bind:value={form.alert_after_hours} aria-describedby="schedule-alert-hint" /></label>
      <p id="schedule-alert-hint" class="-mt-1 text-xs text-muted">{t('schedule.alertHint')}</p>
      <label class="flex flex-col gap-1"><span class="label">{t('schedule.inputs')}</span><textarea class="input h-28 p-2 font-mono text-xs" spellcheck="false" bind:value={inputsText}></textarea></label>
      <label class="flex flex-col gap-1"><span class="label">{t('schedule.notifyEmails')}</span><input class="input" bind:value={emailsText} placeholder="team@example.com" /></label>
      {#if emailsText.trim() || mailOpen || form.notify_mail.success}
        <label class="flex items-center gap-1.5"><input type="checkbox" bind:checked={form.notify_mail.success} />{t('schedule.mailSuccess')}</label>
        <div class="flex flex-wrap gap-2">
          <button type="button" class="btn" aria-expanded={mailOpen} onclick={() => (mailOpen = !mailOpen)}>{#if mailOpen}<ChevronDown size={13} />{:else}<ChevronRight size={13} />{/if}{t('schedule.mailText')}</button>
          <button type="button" class="btn-outline" disabled={testing || !emailsText.trim()} onclick={() => testMail(false)}>{t('schedule.mailTest')}</button>
          {#if form.notify_mail.success}<button type="button" class="btn-outline" disabled={testing || !emailsText.trim()} onclick={() => testMail(true)}>{t('schedule.mailTestSuccess')}</button>{/if}
        </div>
        {#if mailOpen}
          <div class="flex flex-col gap-2 border-l-2 border-line pl-3">
            <p class="text-xs text-muted">{t('schedule.mailHint')}</p>
            <pre class="overflow-auto border border-line bg-panel p-2 font-mono text-xs whitespace-pre-wrap">{mailFields}{'\n'}{mailCells}</pre>
            <label class="flex items-center gap-1.5"><input type="checkbox" bind:checked={form.notify_mail.html} />{t('schedule.mailHtml')}</label>
            <label class="flex flex-col gap-1"><span class="label">{t('schedule.mailFailSubject')}</span><input class="input font-mono text-xs" maxlength="1000" bind:value={form.notify_mail.subject} /></label>
            <label class="flex flex-col gap-1"><span class="label">{t('schedule.mailFailBody')}</span><textarea class="input h-28 p-2 font-mono text-xs" spellcheck="false" bind:value={form.notify_mail.text}></textarea></label>
            {#if form.notify_mail.success}
              <label class="flex flex-col gap-1"><span class="label">{t('schedule.mailOkSubject')}</span><input class="input font-mono text-xs" maxlength="1000" bind:value={form.notify_mail.success_subject} /></label>
              <label class="flex flex-col gap-1"><span class="label">{t('schedule.mailOkBody')}</span><textarea class="input h-28 p-2 font-mono text-xs" spellcheck="false" bind:value={form.notify_mail.success_text}></textarea></label>
            {/if}
          </div>
        {/if}
      {/if}
      {#if isAdmin && (serviceUsers.length || form.run_as)}
        <label class="flex flex-col gap-1"><span class="label">{t('schedule.runsAs')}</span>
          <select class="input" value={form.run_as} onchange={(e) => setRunAs(e.currentTarget.value)}>
            <option value="">{editing?.username ?? session.user?.username}</option>
            {#each serviceUsers as u (u.id)}<option value={u.id}>{u.display_name || u.username}</option>{/each}
            {#if form.run_as && !serviceUsers.some((u) => u.id === form.run_as)}<option value={form.run_as}>{editing?.run_as_name || form.run_as}</option>{/if}
          </select>
        </label>
        <p class="-mt-1 text-xs text-muted">{t('schedule.runAsHint')}</p>
        {#if stale}
          <p class="flex items-center gap-2 text-xs text-warn">{t('schedule.needsApproval')}{#if approved}<button type="button" class="btn-outline" onclick={() => (form.run_as_version = approved)}>{t('schedule.approve', { version: approved })}</button>{/if}</p>
        {/if}
      {/if}
      {#if !form.run_as}<p class="flex gap-1.5 text-xs text-muted"><CalendarClock size={13} class="mt-0.5 shrink-0" />{t('schedule.unattended')}</p>{/if}
      {#if formError}<p class="text-xs text-danger" role="alert">{formError}</p>{/if}
    </form>
    {#snippet footer()}
      <button class="btn" onclick={() => (open = false)}>{t('common.cancel')}</button>
      <button class="btn-primary" type="submit" form="schedule-form" disabled={saving}>{t('common.save')}</button>
    {/snippet}
  </Modal>
{/if}
