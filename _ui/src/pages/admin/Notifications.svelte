<script lang="ts">
  import { LoaderCircle, Send } from '@lucide/svelte';
  import PasswordInput from '@/lib/components/ui/PasswordInput.svelte';
  import { api } from '@/lib/api/client';
  import { t } from '@/lib/i18n/index.svelte';
  import { errorMessage, toast } from '@/lib/stores/toast.svelte';

  // Where failed scheduled runs are reported. Saved secrets are never sent
  // back; an empty secret field keeps them.
  interface Settings {
    webhook_enabled: boolean;
    webhook_host: string;
    mail: '' | 'smtp' | 'nightmail';
    from: string;
    to: string[];
    attach: boolean;
    // Who notebook programs may email.
    program_to: string[];
    smtp_host: string;
    smtp_port: number;
    smtp_tls: 'starttls' | 'tls' | 'none';
    smtp_username: string;
    has_smtp_password: boolean;
    nightmail_url: string;
    has_nightmail_key: boolean;
  }

  let form = $state<Settings | null>(null);
  let toText = $state('');
  let programText = $state('');
  let webhookUrl = $state('');
  let smtpPassword = $state('');
  let nightmailKey = $state('');
  let error = $state('');
  let busy = $state(false);

  function apply(v: Settings) {
    form = v;
    toText = v.to.join(', ');
    programText = v.program_to.join(', ');
    webhookUrl = smtpPassword = nightmailKey = '';
  }
  void api.get<Settings>('/admin/notifications').then(apply, (e) => (error = errorMessage(e)));

  async function save(e: SubmitEvent) {
    e.preventDefault();
    if (!form) return;
    busy = true;
    error = '';
    try {
      apply(
        await api.put<Settings>('/admin/notifications', {
          webhook_enabled: form.webhook_enabled, mail: form.mail, from: form.from, attach: form.attach,
          to: toText.split(/[,;\s]+/).filter(Boolean), program_to: programText.split(/[,;\s]+/).filter(Boolean),
          smtp_host: form.smtp_host, smtp_port: Number(form.smtp_port) || 0, smtp_tls: form.smtp_tls, smtp_username: form.smtp_username,
          nightmail_url: form.nightmail_url,
          webhook_url: webhookUrl.trim() || null, smtp_password: smtpPassword || null, nightmail_key: nightmailKey.trim() || null,
        }),
      );
      toast(t('admin.notify.saved'), 'success');
    } catch (e) {
      error = errorMessage(e);
    } finally {
      busy = false;
    }
  }

  async function test() {
    busy = true;
    error = '';
    try {
      const res = await api.post<{ ok: boolean; message?: string }>('/admin/notifications/test');
      if (res.ok) toast(t('admin.notify.testOk'), 'success');
      else error = res.message ?? '';
    } catch (e) {
      error = errorMessage(e);
    } finally {
      busy = false;
    }
  }
</script>

<form class="max-w-3xl space-y-4 border-t border-line px-6 py-5" onsubmit={save}>
  <div>
    <h2 class="text-sm font-semibold">{t('admin.notify.title')}</h2>
    <p class="hint mt-0.5">{t('admin.notify.description')}</p>
  </div>
  {#if form}
    <fieldset disabled={busy} class="space-y-4">
      <section class="space-y-2">
        <label class="flex items-center gap-2 text-sm"><input type="checkbox" bind:checked={form.webhook_enabled} />{t('admin.notify.webhook')}</label>
        {#if form.webhook_enabled}
          <input class="input font-mono" type="url" bind:value={webhookUrl} required={!form.webhook_host} aria-label={t('admin.notify.webhookUrl')} placeholder={form.webhook_host ? `${form.webhook_host} · ${t('admin.unchanged')}` : 'https://hooks.example.com/…'} autocomplete="off" />
        {/if}
      </section>
      <section class="grid grid-cols-2 gap-3">
        <div class="col-span-2">
          <label class="label" for="n-mail">{t('admin.notify.mail')}</label>
          <select id="n-mail" class="input max-w-xs" bind:value={form.mail}>
            <option value="">{t('admin.notify.mailOff')}</option>
            <option value="smtp">SMTP</option>
            <option value="nightmail">Nightmail (HTTP)</option>
          </select>
        </div>
        {#if form.mail}
          <div><label class="label" for="n-from">{t('admin.notify.from')}</label><input id="n-from" class="input" bind:value={form.from} required placeholder="Dataport <dataport@example.com>" /></div>
          <div><label class="label" for="n-to">{t('admin.notify.to')}</label><input id="n-to" class="input" bind:value={toText} placeholder="ops@example.com" /></div>
        {/if}
        {#if form.mail === 'smtp'}
          <div><label class="label" for="n-host">{t('admin.notify.smtpHost')}</label><input id="n-host" class="input font-mono" bind:value={form.smtp_host} required placeholder="smtp.example.com" /></div>
          <div class="grid grid-cols-2 gap-3">
            <div><label class="label" for="n-port">{t('admin.conn.port')}</label><input id="n-port" class="input font-mono" type="number" min="1" max="65535" bind:value={form.smtp_port} required /></div>
            <div><label class="label" for="n-tls">{t('admin.conn.tls')}</label><select id="n-tls" class="input" bind:value={form.smtp_tls}><option value="starttls">STARTTLS</option><option value="tls">TLS</option><option value="none">{t('admin.conn.tlsOff')}</option></select></div>
          </div>
          <div><label class="label" for="n-user">{t('admin.conn.username')}</label><input id="n-user" class="input font-mono" bind:value={form.smtp_username} autocomplete="off" /></div>
          <div><label class="label" for="n-pass">{t('admin.conn.password')}{#if form.has_smtp_password} <span class="font-normal text-faint">{t('admin.unchanged')}</span>{/if}</label><PasswordInput id="n-pass" class="input font-mono" bind:value={smtpPassword} autocomplete="new-password" /></div>
        {:else if form.mail === 'nightmail'}
          <div><label class="label" for="n-url">{t('admin.notify.apiUrl')}</label><input id="n-url" class="input font-mono" type="url" bind:value={form.nightmail_url} /></div>
          <div><label class="label" for="n-key">{t('admin.conn.apiKey')}{#if form.has_nightmail_key} <span class="font-normal text-faint">{t('admin.unchanged')}</span>{/if}</label><PasswordInput id="n-key" class="input font-mono" bind:value={nightmailKey} autocomplete="new-password" /></div>
        {/if}
        {#if form.mail}<label class="col-span-2 flex items-center gap-2 text-sm"><input type="checkbox" bind:checked={form.attach} />{t('admin.notify.attach')}</label>
          <div class="col-span-2"><label class="label" for="n-program">{t('admin.notify.programTo')}</label><input id="n-program" class="input" bind:value={programText} placeholder="@example.com, partner@example.org" /></div>{/if}
      </section>
      <div class="flex items-center gap-2">
        <button type="submit" class="btn-primary">{t('common.save')}</button>
        <button type="button" class="btn-outline" onclick={test}>{#if busy}<LoaderCircle size={14} class="animate-spin" />{:else}<Send size={14} />{/if}{t('admin.notify.test')}</button>
      </div>
    </fieldset>
  {/if}
  {#if error}<p role="alert" class="text-xs break-words whitespace-pre-wrap text-danger">{error}</p>{/if}
</form>
