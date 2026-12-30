<script lang="ts">
  import PasswordInput from '@/lib/components/ui/PasswordInput.svelte';
  import { t } from '@/lib/i18n/index.svelte';
  import { PlugZap, LoaderCircle, CircleCheck, CircleX, ChevronRight, ChevronLeft } from '@lucide/svelte';
  import Modal from '@/lib/components/ui/Modal.svelte';
  import DbPicker from '@/lib/components/ui/DbPicker.svelte';
  import DbIcon from '@/lib/components/ui/DbIcon.svelte';
  import { dbLabel } from '@/lib/helper/databases';
  import { api } from '@/lib/api/client';
  import type { Access, Connection, DriverList, Limits } from '@/lib/api/types';
  import LimitsFields from '@/lib/components/ui/LimitsFields.svelte';
  import ConnectionAccess from '@/pages/admin/ConnectionAccess.svelte';
  import ConnectionSecurity from '@/pages/admin/ConnectionSecurity.svelte';
  import { admin } from '@/pages/admin/admin.svelte';
  import { errorMessage, toast } from '@/lib/stores/toast.svelte';

  // personal is a connection users create for themselves: a shared account,
  // the server's pool defaults, and no access list or visibility options.
  // clone fills a new connection from another one; its saved proxy, and
  // the password where the server allows, are kept unless changed.
  let {
    connection,
    clone = null,
    personal = false,
    onclose,
    onsaved,
  }: { connection: Connection | null; clone?: Connection | null; personal?: boolean; onclose: () => void; onsaved: () => void } = $props();

  // svelte-ignore state_referenced_locally
  const c = connection;
  // svelte-ignore state_referenced_locally
  const src = c ? null : clone;
  // svelte-ignore state_referenced_locally
  const ownForm = personal;
  // The values the form starts from: the connection edited or the one copied.
  const from = c ?? src;
  // svelte-ignore state_referenced_locally
  const base = personal ? '/my-connections' : '/admin/connections';

  // Users get the database types they may pick from their own endpoint.
  let own = $state<DriverList | null>(null);
  // svelte-ignore state_referenced_locally
  if (personal) void api.get<DriverList>('/my-connections/drivers').then((v) => (own = v), (e) => (error = errorMessage(e)));
  const drivers = $derived(personal ? (own?.drivers ?? []) : admin.drivers);
  const filesEnabled = $derived(personal ? !!own?.files_enabled : admin.filesEnabled);
  const odbcDialects = $derived(personal ? (own?.odbc_dialects ?? []) : admin.odbcDialects);

  let form = $state({
    name: c?.name ?? (src ? t('admin.conn.copyName', { name: src.name }).slice(0, 100) : ''),
    description: from?.description ?? '',
    db_type: from?.db_type ?? 'postgres',
    host: from?.host ?? '',
    port: from?.port || ('' as number | ''),
    database: from?.database ?? '',
    username: from?.username ?? '',
    password: '',
    options: { ...(from?.options ?? {}) } as Record<string, string>,
    color: from?.color ?? '',
    read_only: from?.read_only ?? true,
    production: from?.production ?? false,
    user_credentials: ownForm ? false : (from?.user_credentials ?? false),
    limits: { ...(from?.limits ?? {}) } as Limits,
    max_rows: from?.max_rows || ('' as number | ''),
    timeout_s: (from ? Math.round(from.timeout_ms / 1000) : 0) || ('' as number | ''),
    access: (from?.access ?? []).map((a) => ({ ...a })) as Access[],
    hide_workspace: from?.hide_workspace ?? false,
    hide_notebooks: from?.hide_notebooks ?? false,
    hide_mcp: from?.hide_mcp ?? false,
    notebook_only: from?.notebook_only ?? false,
    allow_clone: from?.allow_clone ?? false,
    proxy: from?.proxy ?? '',
  });

  // A new connection starts by choosing the database; a copy has one.
  let step = $state<'pick' | 'details'>(from ? 'details' : 'pick');
  // A copy keeps the source's saved password until the user types one.
  let changePassword = $state(!c && !src?.has_password);
  let busy = $state(false);
  let testing = $state(false);
  let test = $state<{ ok: boolean; message?: string; duration_ms?: number } | null>(null);
  let error = $state('');

  const driver = $derived(drivers.find((d) => d.type === form.db_type));
  const target = $derived(driver?.target ?? 'network');
  // Trino, Databricks, Oracle and the file databases call the database field
  // differently.
  const databaseLabel = $derived(
    target === 'file'
      ? t('admin.conn.filePath')
      : form.db_type === 'trino' || form.db_type === 'databricks'
        ? t('admin.conn.catalog')
        : form.db_type === 'oracle'
          ? t('admin.conn.serviceName')
          : form.db_type === 'redis' || form.db_type === 'valkey'
            ? t('admin.conn.dbNumber')
            : form.db_type === 'dynamodb'
              ? t('admin.conn.region')
              : form.db_type === 'cassandra' || form.db_type === 'scylladb'
                ? t('admin.conn.keyspace')
            : t('admin.conn.database'),
  );
  const databricksToken = $derived(form.db_type === 'databricks' && !form.options.auth);
  // Qdrant signs in with an API key alone and has no database to choose.
  // Qdrant and Pinecone sign in with an API key alone.
  const qdrant = $derived(form.db_type === 'qdrant' || form.db_type === 'pinecone');
  // An HTTP API has a base URL, an account and the requests it allows.
  const http = $derived(form.db_type === 'http');
  // Search engines have indices, not databases to choose.
  const noDatabase = $derived(qdrant || http || form.db_type === 'elasticsearch' || form.db_type === 'opensearch');
  // Cloud services with a fixed address need no host.
  const hostOptional = $derived(!!driver?.host_optional);
  // These sign in with an account, or with an API key in the password alone.
  const keyOrAccount = $derived(['milvus', 'elasticsearch', 'opensearch', 'chroma'].includes(form.db_type));
  // The proxy goes with the request only when it was changed; the saved one
  // stays as it is otherwise, its password masked in the form. A copy keeps
  // the source's saved proxy the same way; one shown without its password
  // is sent as typed.
  const proxyChanged = $derived(
    c
      ? form.proxy.trim() !== (c.proxy ?? '')
      : src
        ? !(form.proxy.trim() === (src.proxy ?? '') && (src.proxy ?? '').includes(':xxxxx@'))
        : form.proxy.trim() !== '',
  );
  const proxyAvailable = $derived(!!driver?.proxy);
  // Open when a proxy or limits are saved, then as the user leaves them:
  // bound to the form, they would fold while being typed in.
  // svelte-ignore state_referenced_locally
  let proxyOpen = $state(!!from?.proxy);
  // svelte-ignore state_referenced_locally
  let limitsOpen = $state(Object.values(from?.limits ?? {}).some(Boolean));
  // An Oracle connection names its servers by host and port, or by a full
  // connect descriptor as in tnsnames.ora.
  // svelte-ignore state_referenced_locally
  let useDescriptor = $state(!!from?.options?.descriptor);

  function setDescriptor(on: boolean) {
    useDescriptor = on;
    if (on) {
      form.host = '';
      form.port = '';
      form.database = '';
      delete form.options.sid;
    } else delete form.options.descriptor;
  }

  const canTest = $derived(
    target === 'file' ? !!form.database : target === 'dsn' ? !!form.options.dsn : !!form.host || hostOptional || (useDescriptor && !!form.options.descriptor),
  );

  // A copy keeps the saved password only for the same server and account;
  // once those change, the password field opens for a new one.
  const sameServer = $derived(
    !!src &&
      form.db_type === src.db_type &&
      form.host.trim().toLowerCase() === (src.host ?? '').trim().toLowerCase() &&
      (Number(form.port) || 0) === (src.port || 0) &&
      form.username.trim() === (src.username ?? '') &&
      (form.options.dsn ?? '') === (src.options?.dsn ?? '') &&
      (form.options.descriptor ?? '') === (src.options?.descriptor ?? '') &&
      (form.options.params ?? '') === (src.options?.params ?? '') &&
      !proxyChanged,
  );
  $effect(() => {
    if (src?.has_password && !sameServer) changePassword = true;
  });

  function choose() {
    // Options of another database type do not apply.
    if (form.db_type !== (from?.db_type ?? '')) form.options = {};
    if (target === 'file' || personal || http) form.user_credentials = false;
    step = 'details';
  }
  const colors = ['', '#ef4444', '#f59e0b', '#22c55e', '#3b82f6', '#a855f7', '#ec4899'];

  function body() {
    return {
      name: form.name,
      description: form.description,
      db_type: form.db_type,
      host: form.host,
      port: Number(form.port) || 0,
      database: form.database,
      username: form.username,
      password: changePassword ? form.password : null,
      options: Object.fromEntries(Object.entries(form.options).filter(([, v]) => v !== '')),
      color: form.color,
      read_only: form.read_only,
      production: form.production,
      user_credentials: form.user_credentials,
      limits: form.limits,
      max_rows: Number(form.max_rows) || 0,
      timeout_ms: (Number(form.timeout_s) || 0) * 1000,
      access: form.access,
      hide_workspace: form.hide_workspace,
      hide_notebooks: form.hide_notebooks,
      hide_mcp: form.hide_mcp,
      notebook_only: form.notebook_only,
      allow_clone: form.allow_clone,
      clone_of: src?.id ?? '',
      proxy: proxyChanged ? form.proxy.trim() : null,
    };
  }

  async function runTest() {
    testing = true;
    test = null;
    try {
      test = await api.post(`${base}/test`, { ...body(), id: c?.id ?? src?.id ?? '' });
    } catch (e) {
      test = { ok: false, message: errorMessage(e) };
    } finally {
      testing = false;
    }
  }

  async function submit(e: SubmitEvent) {
    e.preventDefault();
    busy = true;
    error = '';
    try {
      if (c) await api.put(`${base}/${c.id}`, body());
      else await api.post(base, body());
      toast(c ? t('admin.conn.updated') : t('admin.conn.created'), 'success');
      onsaved();
    } catch (err) {
      error = errorMessage(err);
    } finally {
      busy = false;
    }
  }
</script>

<Modal
  title={c ? t('admin.conn.edit', { name: c.name }) : src ? t('admin.conn.copyOf', { name: src.name }) : step === 'pick' ? t('picker.title') : t('admin.conn.newOf', { type: dbLabel(form.db_type) })}
  {onclose}
  width={step === 'pick' ? 'max-w-3xl' : 'max-w-2xl'}
>
  {#if step === 'pick'}
    <DbPicker {drivers} {filesEnabled} bind:selected={form.db_type} onnext={choose} />
  {:else}
  <form id="conn-form" onsubmit={submit} class="space-y-5">
    {#if src}
      <p class="rounded-md bg-sunken px-3 py-2 text-xs text-muted">
        {personal && !src.has_password ? t('admin.conn.copyHintPersonal') : t('admin.conn.copyHint')}
      </p>
    {/if}
    <section class="grid grid-cols-6 gap-3">
      <div class="col-span-4">
        <label class="label" for="c-name">{t('admin.conn.name')}</label>
        <input id="c-name" class="input" bind:value={form.name} required maxlength="100" placeholder={t('admin.conn.namePlaceholder')} />
      </div>
      <div class="col-span-2">
        <span class="label">{t('admin.conn.type')}</span>
        {#if from}
          <span class="input flex items-center gap-2 bg-sunken"><DbIcon type={form.db_type} /> {dbLabel(form.db_type)}</span>
        {:else}
          <button type="button" class="input flex items-center gap-2 text-left hover:bg-hover" onclick={() => (step = 'pick')} title={t('picker.change')}>
            <DbIcon type={form.db_type} /> <span class="flex-1">{dbLabel(form.db_type)}</span> <ChevronLeft size={13} class="text-faint" />
          </button>
        {/if}
      </div>
      <div class="col-span-6">
        <label class="label" for="c-desc">{t('admin.conn.descriptionLabel')} <span class="font-normal text-faint">{t('admin.conn.visibleToUsers')}</span></label>
        <input id="c-desc" class="input" bind:value={form.description} />
      </div>
      {#if target === 'network'}
        {#if form.db_type === 'oracle'}
          <div class="col-span-6 flex gap-1 text-xs">
            {#each [false, true] as on (on)}
              <button
                type="button"
                class="rounded-md border px-2.5 py-1 {useDescriptor === on ? 'border-accent bg-accent-soft' : 'border-line hover:bg-hover'}"
                aria-pressed={useDescriptor === on}
                onclick={() => setDescriptor(on)}>{on ? t('admin.conn.byDescriptor') : t('admin.conn.byHost')}</button
              >
            {/each}
          </div>
        {/if}
        {#if useDescriptor && form.db_type === 'oracle'}
          <div class="col-span-6">
            <label class="label" for="c-descriptor">{t('admin.conn.descriptor')}</label>
            <textarea
              id="c-descriptor"
              class="input min-h-24 font-mono text-xs"
              bind:value={form.options.descriptor}
              required
              spellcheck="false"
              placeholder="(DESCRIPTION=(ADDRESS_LIST=(ADDRESS=(PROTOCOL=TCP)(HOST=db1)(PORT=1521))(ADDRESS=(PROTOCOL=TCP)(HOST=db2)(PORT=1521)))(CONNECT_DATA=(SERVICE_NAME=app)))"
            ></textarea>
            <p class="hint mt-1">{t('admin.conn.descriptorHint')}</p>
          </div>
        {:else}
        <div class={http ? 'col-span-6' : 'col-span-4'}>
          <label class="label" for="c-host">{http ? t('admin.conn.httpBase') : t('admin.conn.host')}</label>
          <input id="c-host" class="input font-mono" bind:value={form.host} required={!hostOptional} placeholder={http ? 'https://api.example.com' : form.db_type === 'dynamodb' ? t('admin.conn.dynamoHost') : hostOptional ? 'api.pinecone.io' : form.db_type === 'mongodb' ? 'db.internal  ·  mongodb+srv://cluster0.example.mongodb.net' : 'db.internal'} />
        </div>
        {#if http}
          <div class="col-span-6">
            <label class="label" for="c-allow">{t('admin.conn.httpAllow')}</label>
            <textarea id="c-allow" class="input min-h-20 p-2 font-mono text-xs" bind:value={form.options.allow} required spellcheck="false" placeholder={'POST /v1/hierarchies/*/bulk-import\nGET /v1/hierarchies/**'}></textarea>
            <p class="hint mt-1">{t('admin.conn.httpAllowHint')}</p>
          </div>
          <div class="col-span-3">
            <label class="label" for="c-authheader">{t('admin.conn.httpAuthHeader')} <span class="font-normal text-faint">{t('admin.conn.optional')}</span></label>
            <input id="c-authheader" class="input font-mono" bind:value={form.options.auth_header} placeholder="X-Api-Key" />
          </div>
          <p class="hint col-span-3 self-end">{t('admin.conn.httpAuthHint')}</p>
        {:else}
        <div class="col-span-2">
          <label class="label" for="c-port">{t('admin.conn.port')}</label>
          <input id="c-port" class="input font-mono" type="number" min="0" max="65535" bind:value={form.port} placeholder={String(driver?.default_port ?? '')} />
        </div>
        {/if}
        {#if !noDatabase}
        <div class="col-span-2">
          <label class="label" for="c-db">{databaseLabel}</label>
          <input id="c-db" class="input font-mono" bind:value={form.database} required={form.db_type === 'trino' || form.db_type === 'dynamodb'} placeholder={form.db_type === 'dynamodb' ? 'eu-central-1' : form.db_type === 'chroma' ? 'tenant/database' : form.db_type === 'redis' || form.db_type === 'valkey' ? '0' : ''} />
        </div>
        {/if}
        {#if form.db_type === 'cassandra' || form.db_type === 'scylladb'}
          <div class="col-span-2">
            <label class="label" for="c-dc">{t('admin.conn.localDc')} <span class="font-normal text-faint">{t('admin.conn.optional')}</span></label>
            <input id="c-dc" class="input font-mono" bind:value={form.options.dc} placeholder="datacenter1" />
          </div>
          <div class="col-span-2">
            <label class="label" for="c-cons">{t('admin.conn.consistency')}</label>
            <select id="c-cons" class="input" bind:value={form.options.consistency}>
              <option value="">{t('admin.conn.default', { value: 'LOCAL_QUORUM' })}</option>
              {#each ['ONE', 'LOCAL_ONE', 'QUORUM', 'ALL'] as c (c)}<option value={c}>{c}</option>{/each}
            </select>
          </div>
        {/if}
        {#if form.db_type === 'mongodb'}
          <div class="col-span-4">
            <span class="label">{t('admin.conn.mongoSrv')}</span>
            <label class="flex h-7 items-center gap-2 text-sm">
              <input type="checkbox" checked={form.options.srv === 'true'} onchange={(e) => (form.options.srv = (e.target as HTMLInputElement).checked ? 'true' : '')} />
              mongodb+srv://
            </label>
            <p class="hint mt-1">{t('admin.conn.mongoHint')}</p>
          </div>
        {/if}
        {#if form.db_type === 'databricks'}
          <div class="col-span-4">
            <label class="label" for="c-httppath">{t('admin.conn.httpPath')}</label>
            <input id="c-httppath" class="input font-mono" bind:value={form.options.http_path} required placeholder="/sql/1.0/warehouses/1234567890abcdef" />
            <p class="hint mt-1">{t('admin.conn.httpPathHint')}</p>
          </div>
          <div class="col-span-2">
            <label class="label" for="c-dbxauth">{t('admin.conn.dbxAuth')}</label>
            <select id="c-dbxauth" class="input" bind:value={form.options.auth}>
              <option value="">{t('admin.conn.dbxAuthToken')}</option>
              <option value="m2m">{t('admin.conn.dbxAuthM2m')}</option>
            </select>
          </div>
        {/if}
        {#if form.db_type === 'oracle'}
          <div class="col-span-2">
            <label class="label" for="c-sid">SID <span class="font-normal text-faint">{t('admin.conn.sidHint')}</span></label>
            <input id="c-sid" class="input font-mono" bind:value={form.options.sid} />
          </div>
        {/if}
        {/if}
        {#if driver?.params}
          <div class="col-span-6">
            <label class="label" for="c-params">{t('admin.conn.params')} <span class="font-normal text-faint">{t('admin.conn.optional')}</span></label>
            <textarea
              id="c-params"
              class="input min-h-16 font-mono text-xs"
              bind:value={form.options.params}
              spellcheck="false"
              placeholder={form.db_type === 'postgres'
                ? 'application_name=reporting\ntarget_session_attrs=read-write\nsearch_path=app,public'
                : form.db_type === 'mssql'
                  ? 'app name=reporting\nApplicationIntent=ReadOnly\nconnection timeout=30'
                  : form.db_type === 'mongodb'
                    ? 'authSource=app\nreplicaSet=rs0\nreadPreference=secondaryPreferred'
                    : "sql_mode='ANSI_QUOTES'\nwait_timeout=600"}
            ></textarea>
            <p class="hint mt-1">{form.db_type === 'mysql' || form.db_type === 'mariadb' ? t('admin.conn.paramsHintMysql') : form.db_type === 'mongodb' ? t('admin.conn.paramsHintMongo') : t('admin.conn.paramsHint')}</p>
          </div>
        {/if}
      {:else if target === 'file'}
        <div class="col-span-6">
          <label class="label" for="c-file">{databaseLabel}</label>
          <input id="c-file" class="input font-mono" bind:value={form.database} required placeholder={form.db_type === 'duckdb' ? 'analytics.duckdb' : 'app.db'} />
          <p class="hint mt-1">{t('admin.conn.filePathHint')}</p>
        </div>
      {:else}
        <div class="col-span-6">
          <label class="label" for="c-dsn">{t('admin.conn.connString')}</label>
          <input id="c-dsn" class="input font-mono" bind:value={form.options.dsn} required placeholder="DSN=warehouse  ·  Driver={'{'}Ingres{'}'};Server=@db,tcp_ip,II;Database=app" />
          <p class="hint mt-1">{t('admin.conn.connStringHint')}</p>
        </div>
        <div class="col-span-3">
          <label class="label" for="c-dialect">{t('admin.conn.dialect')}</label>
          <select id="c-dialect" class="input" bind:value={form.options.dialect}>
            {#each odbcDialects as d (d)}<option value={d}>{d || t('admin.conn.dialectStandard')}</option>{/each}
          </select>
        </div>
      {/if}
      {#if target !== 'file' && !personal && !http}
      <div class="col-span-6">
        <span class="label">{t('admin.conn.auth')}</span>
        <div class="grid grid-cols-2 gap-2">
          {#each [false, true] as perUser (perUser)}
            <label
              class="flex cursor-pointer items-start gap-2 rounded-md border px-3 py-2 text-sm {form.user_credentials === perUser
                ? 'border-accent bg-accent-soft'
                : 'border-line hover:bg-hover'}"
            >
              <input type="radio" name="c-auth" class="mt-0.5" checked={form.user_credentials === perUser} onchange={() => { form.user_credentials = perUser; if (perUser) form.notebook_only = false; }} />
              <span>
                <span class="block font-medium">{perUser ? t('admin.conn.authPerUser') : t('admin.conn.authShared')}</span>
                <span class="block text-xs text-muted">{perUser ? t('admin.conn.authPerUserHint') : t('admin.conn.authSharedHint')}</span>
              </span>
            </label>
          {/each}
        </div>
        {#if form.user_credentials}
          <p class="mt-1.5 text-xs text-muted">{t('admin.conn.testAccountHint')}</p>
        {/if}
      </div>
      {/if}
      {#if target !== 'file'}
      <!-- A Databricks token signs in alone; a service principal has a client id. -->
      {#if !databricksToken && !qdrant}
      <div class="col-span-2">
        <label class="label" for="c-user">{form.user_credentials ? t('admin.conn.testUsername') : form.db_type === 'databricks' ? t('admin.conn.clientId') : form.db_type === 'dynamodb' ? t('admin.conn.accessKeyId') : t('admin.conn.username')}</label>
        <input id="c-user" class="input font-mono" bind:value={form.username} autocomplete="off" />
      </div>
      {/if}
      <div class="col-span-2">
        <label class="label" for="c-pass">{form.user_credentials ? t('admin.conn.testPassword') : databricksToken ? t('admin.conn.accessToken') : qdrant ? t('admin.conn.apiKey') : form.db_type === 'databricks' ? t('admin.conn.clientSecret') : form.db_type === 'dynamodb' ? t('admin.conn.secretAccessKey') : t('admin.conn.password')}</label>
        {#if changePassword || form.user_credentials}
          <PasswordInput id="c-pass" class="input font-mono" bind:value={form.password} autocomplete="new-password" />
        {:else}
          <button type="button" class="input text-left text-muted" onclick={() => (changePassword = true)}>
            {from?.has_password ? (src ? t('admin.conn.copiedPassword') : t('admin.unchanged')) : t('admin.notSet')}
          </button>
        {/if}
      </div>
      {#if keyOrAccount}
        <p class="hint col-span-6 -mt-2">{t('admin.conn.keyOrAccount')}</p>
      {/if}
      {/if}
      <div class="col-span-3">
        <ConnectionSecurity bind:options={form.options} dbType={form.db_type} {target} />
      </div>
      <div class="col-span-3">
        <span class="label">{t('admin.conn.color')}</span>
        <div class="flex h-7 items-center gap-2">
          {#each colors as col (col)}
            <button
              type="button"
              class="size-5 rounded-full border {form.color === col ? 'ring-2 ring-focus ring-offset-2 ring-offset-raised' : 'border-line'}"
              style="background:{col || 'transparent'}"
              onclick={() => (form.color = col)}
              aria-label={col || t('admin.conn.colorNone')}
            ></button>
          {/each}
        </div>
      </div>
    </section>

    {#if proxyAvailable}
      <details class="group rounded-md border border-line" bind:open={proxyOpen}>
        <summary class="flex cursor-pointer list-none items-center gap-2 px-3 py-2 text-sm select-none hover:bg-hover">
          <ChevronRight size={14} class="text-faint disclosure-icon" />
          <span class="font-medium">{t('admin.conn.proxy')}</span>
          <span class="truncate font-mono text-xs text-muted">{form.proxy.trim() || t('admin.conn.proxyNone')}</span>
        </summary>
        <div class="space-y-1 border-t border-line-soft px-3 pt-2.5 pb-3">
          <label class="label" for="c-proxy">{t('admin.conn.proxyUrl')}</label>
          <input id="c-proxy" class="input font-mono" bind:value={form.proxy} autocomplete="off" spellcheck="false" placeholder="socks5://user:password@proxy.example.com:1080" maxlength="2000" />
          <p class="hint">{t('admin.conn.proxyHint')}</p>
        </div>
      </details>
    {/if}

    <section class="flex items-center gap-3">
      <button type="button" class="btn-outline" onclick={runTest} disabled={testing || !canTest}>
        {#if testing}<LoaderCircle size={14} class="animate-spin" />{:else}<PlugZap size={14} />{/if}
        {t('admin.conn.test')}
      </button>
      {#if test}
        {#if test.ok}
          <span class="flex items-center gap-1.5 text-xs text-ok"><CircleCheck size={14} /> {t('admin.conn.connectedIn', { ms: test.duration_ms ?? 0 })}</span>
        {:else}
          <span class="flex min-w-0 items-center gap-1.5 text-xs text-danger"><CircleX size={14} class="shrink-0" /> <span class="truncate" title={test.message}>{test.message}</span></span>
        {/if}
      {/if}
    </section>

    <section class="grid grid-cols-3 gap-3">
      <div>
        <span class="label">{t('admin.conn.mode')}</span>
        <label class="flex min-h-6 items-start gap-2 py-0.5 text-sm leading-snug">
          <input type="checkbox" class="mt-0.5 shrink-0" bind:checked={form.read_only} />
          {personal ? t('myConn.readOnly') : t('admin.conn.readOnlyAll')}
        </label>
        <label class="flex min-h-6 items-start gap-2 py-0.5 text-sm leading-snug" title={t('admin.conn.productionHint')}>
          <input type="checkbox" class="mt-0.5 shrink-0" bind:checked={form.production} disabled={form.read_only} />
          {t('admin.conn.production')}
        </label>
        {#if form.production}
          <label class="flex min-h-6 items-start gap-2 py-0.5 text-sm leading-snug">
            <input type="checkbox" class="mt-0.5 shrink-0" checked={form.options.allow_scheduled === 'true'} onchange={(e) => (form.options.allow_scheduled = e.currentTarget.checked ? 'true' : '')} />
            {t('admin.conn.allowScheduled')}
          </label>
        {/if}
        {#if !form.read_only && (form.production || !http)}
          <label class="flex min-h-6 items-start gap-2 py-0.5 text-sm leading-snug">
            <input type="checkbox" class="mt-0.5 shrink-0" checked={form.options.allow_endpoints === 'true'} onchange={(e) => (form.options.allow_endpoints = e.currentTarget.checked ? 'true' : '')} />
            {t('admin.conn.allowEndpoints')}
          </label>
        {/if}
      </div>
      <div>
        <label class="label" for="c-rows">{t('admin.conn.maxRows')} <span class="font-normal text-faint">{t('admin.defaultHint')}</span></label>
        <input id="c-rows" class="input" type="number" min="0" bind:value={form.max_rows} />
      </div>
      <div>
        <label class="label" for="c-timeout">{t('admin.conn.timeout')} <span class="font-normal text-faint">{t('admin.defaultHint')}</span></label>
        <input id="c-timeout" class="input" type="number" min="0" bind:value={form.timeout_s} />
      </div>
    </section>

    {#if !personal}
    <section>
      <span class="label">{t('admin.conn.visibility')}</span>
      <div class="grid grid-cols-2 gap-x-4 gap-y-1">
        <label class="flex items-center gap-2 text-sm" title={t('admin.conn.showWorkspaceHint')}>
          <input type="checkbox" checked={!form.hide_workspace && !form.notebook_only} disabled={form.notebook_only} onchange={(e) => (form.hide_workspace = !e.currentTarget.checked)} />
          {t('admin.conn.showWorkspace')}
        </label>
        <label class="flex items-center gap-2 text-sm" title={t('admin.conn.showNotebooksHint')}>
          <input type="checkbox" checked={!form.hide_notebooks} disabled={form.notebook_only} onchange={(e) => (form.hide_notebooks = !e.currentTarget.checked)} />
          {t('admin.conn.showNotebooks')}
        </label>
        <label class="flex items-center gap-2 text-sm" title={t('admin.conn.showMcpHint')}>
          <input type="checkbox" checked={!form.hide_mcp && !form.notebook_only} disabled={form.notebook_only} onchange={(e) => (form.hide_mcp = !e.currentTarget.checked)} />
          {t('admin.conn.showMcp')}
        </label>
        <label class="flex items-center gap-2 text-sm" title={form.user_credentials ? t('admin.conn.notebookOnlyShared') : t('admin.conn.notebookOnlyHint')}>
          <input
            type="checkbox"
            bind:checked={form.notebook_only}
            disabled={form.user_credentials}
            onchange={() => form.notebook_only && (form.hide_notebooks = false)}
          />
          {t('admin.conn.notebookOnly')}
        </label>
      </div>
      <p class="hint mt-1">{form.notebook_only ? t('admin.conn.notebookOnlyHint') : t('admin.conn.visibilityHint')}</p>
      {#if !http}
      <label class="mt-2 flex min-h-6 items-start gap-2 py-0.5 text-sm leading-snug">
        <input type="checkbox" class="mt-0.5 shrink-0" bind:checked={form.allow_clone} />
        <span>
          {t('admin.conn.allowClone')}
          <span class="block text-xs text-muted">{t('admin.conn.allowCloneHint')}</span>
        </span>
      </label>
      {/if}
    </section>

    <details class="group rounded-md border border-line" bind:open={limitsOpen}>
      <summary class="flex cursor-pointer list-none items-center gap-2 px-3 py-2 text-sm select-none hover:bg-hover">
        <ChevronRight size={14} class="text-faint disclosure-icon" />
        <span class="font-medium">{t('limits.title')}</span>
        <span class="text-xs text-muted">{t('limits.summary', { open: form.limits.max_open || admin.poolDefaults.max_open || 0 })}</span>
      </summary>
      <div class="space-y-2 border-t border-line-soft px-3 pt-2.5 pb-3">
        <p class="hint">{form.user_credentials ? t('limits.adminPerUserHint') : t('limits.adminHint')}</p>
        <LimitsFields id="c-limits" bind:value={form.limits} inherited={admin.poolDefaults} />
      </div>
    </details>

    <ConnectionAccess bind:access={form.access} readOnly={form.read_only} />
    {/if}

    {#if error}<p class="rounded-md bg-danger-soft px-3 py-2 text-xs text-danger">{error}</p>{/if}
  </form>
  {/if}

  {#snippet footer()}
    {#if step === 'pick'}
      <span class="mr-auto flex items-center gap-2 text-xs text-muted"><DbIcon type={form.db_type} size={12} /> {dbLabel(form.db_type)}</span>
      <button class="btn-outline" onclick={onclose}>{t('common.cancel')}</button>
      <button class="btn-primary" onclick={choose}>{t('picker.next')} <ChevronRight size={14} /></button>
    {:else}
      {#if !from}<button class="btn-outline mr-auto" onclick={() => (step = 'pick')}><ChevronLeft size={14} /> {t('picker.back')}</button>{/if}
      <button class="btn-outline" onclick={onclose}>{t('common.cancel')}</button>
      <button class="btn-primary" form="conn-form" disabled={busy}>{c ? t('admin.conn.saveChanges') : t('admin.conn.create')}</button>
    {/if}
  {/snippet}
</Modal>
