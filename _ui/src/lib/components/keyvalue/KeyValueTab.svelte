<script lang="ts">
  // A numbered database of a key-value database such as Redis: scan keys
  // by pattern and type, read a key's value by its type, and run commands.
  // Writable connections also add, replace, expire and delete keys; commands
  // that write ask first on production.
  import { onMount, untrack } from 'svelte';
  import { t } from '@/lib/i18n/index.svelte';
  import { Clock, Copy, Database, LoaderCircle, Pencil, Plus, RefreshCw, Search, SquareTerminal, Trash2, TriangleAlert } from '@lucide/svelte';
  import Modal from '@/lib/components/ui/Modal.svelte';
  import JsonEditor from '@/lib/components/editor/JsonEditor.svelte';
  import JsonTree from '@/lib/components/result/json/JsonTree.svelte';
  import { ApiError } from '@/lib/api/client';
  import { kvApi } from '@/lib/api/keyvalue';
  import type { KVValue, StreamEntry, ZMember } from '@/lib/api/types';
  import { connection, type Tab } from '@/lib/stores/workspace.svelte';
  import { withCredentials } from '@/lib/stores/credentials.svelte';
  import { confirmAsked } from '@/lib/stores/confirm.svelte';
  import { errorMessage, toast } from '@/lib/stores/toast.svelte';
  import { copyText } from '@/lib/helper/clipboard';

  let { tab }: { tab: Tab } = $props();

  const conn = $derived(connection(tab.connectionId));
  const writable = $derived(!!conn && !conn.read_only);
  const db = $derived(Number(tab.schema ?? 0));

  const types = ['string', 'hash', 'list', 'set', 'zset', 'stream'];
  // The types a whole value can be written as.
  const writableTypes = ['string', 'hash', 'list', 'set', 'zset'];

  // The scan, the open key and the commands live on the tab, so switching
  // tabs keeps them. The workspace mounts this anew for each tab.
  const view = untrack(() => {
    tab.keyvalue ??= { pattern: '', type: '', keys: [], next: '', ran: false, selected: '', command: '', history: [] };
    return tab.keyvalue;
  });

  let busy = $state(false);
  let error = $state('');
  let value = $state<KVValue | null>(null);
  let valueError = $state('');
  let loadingValue = $state(false);
  let checked = $state<Record<string, boolean>>({});
  let running = $state(false);
  // The open editor: a new key, or the whole value of the open one.
  let editor = $state<{ isNew: boolean; key: string; type: string; text: string; ttl: string } | null>(null);
  let ttlEdit = $state<string | null>(null);
  let consoleEl = $state<HTMLDivElement>();

  const checkedKeys = $derived(view.keys.filter((k) => checked[k.key]).map((k) => k.key));

  function call<T>(fn: () => Promise<T>) {
    return withCredentials(tab.connectionId, fn);
  }

  // write runs a change, asking first where the server holds it back for
  // the production confirmation.
  async function write<T>(what: string, fn: (confirm: boolean) => Promise<T>): Promise<T | undefined> {
    try {
      return await call(() => fn(false));
    } catch (e) {
      if (e instanceof ApiError && e.status === 409 && e.data?.confirmation_required) {
        if (!(await confirmAsked(conn?.name ?? '', what, e.data ?? undefined))) return undefined;
        return await call(() => fn(true));
      }
      throw e;
    }
  }

  async function scan(more = false) {
    error = '';
    busy = true;
    try {
      const res = await call(() =>
        kvApi.scan(tab.connectionId, db, { pattern: view.pattern.trim() || undefined, type: view.type || undefined, cursor: more ? view.next : undefined, limit: 200 }),
      );
      view.keys = more ? [...view.keys, ...res.keys] : res.keys;
      view.next = res.next;
      view.ran = true;
      if (!more) checked = {};
    } catch (e) {
      error = errorMessage(e);
    } finally {
      busy = false;
    }
  }

  async function open(key: string) {
    view.selected = key;
    valueError = '';
    loadingValue = true;
    ttlEdit = null;
    try {
      value = await call(() => kvApi.get(tab.connectionId, db, key));
    } catch (e) {
      value = null;
      valueError = errorMessage(e);
    } finally {
      loadingValue = false;
    }
  }

  async function removeKeys(keys: string[]) {
    if (!keys.length || !confirm(t('kv.deleteConfirm', { n: keys.length }))) return;
    try {
      const res = await write(`DEL ${keys.join(' ')}`, (c) => kvApi.remove(tab.connectionId, db, keys, c));
      if (!res) return;
      toast(t('kv.deleted', { n: res.deleted }), 'success');
      view.keys = view.keys.filter((k) => !keys.includes(k.key));
      checked = {};
      if (keys.includes(view.selected)) {
        view.selected = '';
        value = null;
      }
    } catch (e) {
      toast(errorMessage(e), 'error');
    }
  }

  async function saveTTL() {
    if (ttlEdit === null || !value) return;
    const n = Number(ttlEdit.trim() || 0);
    if (!Number.isInteger(n) || n < 0) {
      toast(t('kv.badTTL'), 'error');
      return;
    }
    const key = value.key;
    try {
      const res = await write(n ? `EXPIRE ${key} ${n}` : `PERSIST ${key}`, (c) => kvApi.expire(tab.connectionId, db, key, n, c));
      if (!res) return;
      ttlEdit = null;
      void open(key);
      void scan();
    } catch (e) {
      toast(errorMessage(e), 'error');
    }
  }

  const samples: Record<string, unknown> = {
    string: '',
    hash: { field: 'value' },
    list: ['a', 'b'],
    set: ['a', 'b'],
    zset: [{ member: 'a', score: 1 }],
  };

  function startNew() {
    editor = { isNew: true, key: view.pattern.replace(/\*.*$/, ''), type: 'string', text: JSON.stringify(samples.string), ttl: '' };
  }

  function startEdit() {
    if (!value) return;
    editor = { isNew: false, key: value.key, type: value.type, text: JSON.stringify(value.value, null, 2), ttl: '' };
  }

  function changeType(type: string) {
    if (!editor) return;
    editor.type = type;
    editor.text = JSON.stringify(samples[type], null, 2);
  }

  async function save() {
    if (!editor) return;
    const e = editor;
    let v: unknown;
    try {
      v = JSON.parse(e.text);
    } catch {
      toast(t('kv.badValue'), 'error');
      return;
    }
    let ttl: number | undefined;
    if (e.ttl.trim()) {
      ttl = Number(e.ttl);
      if (!Number.isInteger(ttl) || ttl < 0) {
        toast(t('kv.badTTL'), 'error');
        return;
      }
    }
    if (!e.key) {
      toast(t('kv.needKey'), 'error');
      return;
    }
    try {
      const res = await write(`SET ${e.key} (${e.type})`, (c) => kvApi.set(tab.connectionId, db, { key: e.key, type: e.type, value: v, ttl, new: e.isNew }, c));
      if (!res) return;
      toast(t('kv.saved'), 'success');
      editor = null;
      void open(e.key);
      void scan();
    } catch (err) {
      toast(errorMessage(err), 'error');
    }
  }

  async function runCommand() {
    const command = view.command.trim();
    if (!command || running) return;
    running = true;
    try {
      const res = await write(command, (c) => kvApi.command(tab.connectionId, db, command, c));
      if (!res) return;
      view.history = [...view.history.slice(-49), { command, reply: res.reply }];
      view.command = '';
      if (res.write) void scan();
    } catch (e) {
      view.history = [...view.history.slice(-49), { command, error: errorMessage(e) }];
    } finally {
      running = false;
      queueMicrotask(() => consoleEl?.scrollTo({ top: consoleEl.scrollHeight }));
    }
  }

  function ttlText(ms: number): string {
    if (ms < 0) return '';
    const s = Math.round(ms / 1000);
    if (s < 120) return `${s}s`;
    if (s < 7200) return `${Math.round(s / 60)}m`;
    if (s < 172800) return `${Math.round(s / 3600)}h`;
    return `${Math.round(s / 86400)}d`;
  }

  function sizeText(v: KVValue): string {
    return v.type === 'string' ? t('kv.bytes', { n: v.length.toLocaleString() }) : t('kv.elements', { n: v.length.toLocaleString() });
  }

  const typeColor: Record<string, string> = {
    string: 'text-type-text',
    hash: 'text-type-struct',
    list: 'text-type-num',
    set: 'text-type-bool',
    zset: 'text-type-int',
    stream: 'text-type-time',
  };

  onMount(() => {
    if (!view.ran) void scan();
    if (view.selected) void open(view.selected);
  });
</script>

<div class="flex h-full flex-col">
  <div class="toolbar gap-2 bg-bg px-3">
    <Database size={14} class="shrink-0 text-obj-table" />
    <span class="text-sm font-medium">db{db}</span>
    <div class="flex-1"></div>
    {#if writable}
      <button class="btn h-[26px] text-xs" onclick={startNew}><Plus size={13} /> {t('kv.add')}</button>
    {/if}
    <button class="icon-btn" onclick={() => { void scan(); if (view.selected) void open(view.selected); }} title={t('common.refresh')} aria-label={t('common.refresh')}>
      <RefreshCw size={14} class={busy ? 'animate-spin' : ''} />
    </button>
  </div>

  <div class="flex min-h-0 flex-1">
    <!-- Keys -->
    <div class="flex w-[38%] min-w-56 flex-col border-r border-line">
      <form class="flex shrink-0 items-center gap-1.5 border-b border-line bg-panel px-2 py-1.5" onsubmit={(e) => { e.preventDefault(); void scan(); }}>
        <div class="relative flex-1">
          <Search size={12} class="pointer-events-none absolute top-1/2 left-2 -translate-y-1/2 text-faint" />
          <input class="input h-[26px] pl-6 font-mono text-xs" bind:value={view.pattern} placeholder="user:*" spellcheck="false" aria-label={t('kv.pattern')} title={t('kv.patternHint')} />
        </div>
        <select class="input h-[26px] w-auto text-xs" bind:value={view.type} aria-label={t('kv.type')} onchange={() => scan()}>
          <option value="">{t('kv.allTypes')}</option>
          {#each types as ty (ty)}<option value={ty}>{ty}</option>{/each}
        </select>
        <button class="btn-primary h-[26px] text-xs" disabled={busy}>{t('kv.scan')}</button>
      </form>

      {#if error}
        <p class="flex items-start gap-1.5 border-b border-line px-3 py-2 text-xs text-danger"><TriangleAlert size={13} class="mt-0.5 shrink-0" /> {error}</p>
      {/if}

      {#if writable && checkedKeys.length}
        <div class="flex shrink-0 items-center gap-2 border-b border-line bg-bg px-2 py-1 text-xs">
          <span class="text-fg-2">{t('vector.selected', { n: checkedKeys.length })}</span>
          <button class="btn h-6 text-xs hover:text-danger" onclick={() => removeKeys(checkedKeys)}><Trash2 size={12} /> {t('vector.deleteSelected')}</button>
        </div>
      {/if}

      <div class="min-h-0 flex-1 overflow-auto" role="listbox" aria-label={t('kv.keys')}>
        {#if busy && !view.keys.length}
          <p class="flex items-center gap-2 p-3 text-sm text-muted"><LoaderCircle size={14} class="animate-spin" /> {t('common.loading')}</p>
        {:else if view.ran && !view.keys.length}
          <p class="p-4 text-center text-sm text-muted">{view.next ? t('kv.noneYet') : t('kv.empty')}</p>
        {/if}
        {#each view.keys as k (k.key)}
          <div
            class="group flex h-7 cursor-pointer items-center gap-2 border-b border-line-soft px-2 text-xs hover:bg-hover {view.selected === k.key ? 'bg-row-active hover:bg-row-active' : ''}"
            role="option"
            tabindex="0"
            aria-selected={view.selected === k.key}
            onclick={() => open(k.key)}
            onkeydown={(e) => { if (e.key === 'Enter') void open(k.key); }}
          >
            {#if writable}
              <input type="checkbox" bind:checked={checked[k.key]} onclick={(e) => e.stopPropagation()} aria-label={t('vector.select')} />
            {/if}
            <span class="w-12 shrink-0 font-mono text-[11px] {typeColor[k.type] ?? 'text-faint'}">{k.type}</span>
            <span class="min-w-0 flex-1 truncate font-mono" title={k.key}>{k.key}</span>
            {#if k.ttl >= 0}<span class="flex shrink-0 items-center gap-0.5 text-[11px] text-faint" title={t('kv.ttl')}><Clock size={10} /> {ttlText(k.ttl)}</span>{/if}
          </div>
        {/each}
        {#if view.next}
          <div class="flex justify-center p-2">
            <button class="btn h-7 text-xs" disabled={busy} onclick={() => scan(true)}>
              {#if busy}<LoaderCircle size={12} class="animate-spin" />{/if}
              {t('kv.more')}
            </button>
          </div>
        {/if}
      </div>
    </div>

    <!-- Value -->
    <div class="flex min-w-0 flex-1 flex-col">
      {#if loadingValue && !value}
        <p class="flex items-center gap-2 p-4 text-sm text-muted"><LoaderCircle size={14} class="animate-spin" /> {t('common.loading')}</p>
      {:else if valueError}
        <p class="flex items-start gap-1.5 p-3 text-xs text-danger"><TriangleAlert size={13} class="mt-0.5 shrink-0" /> {valueError}</p>
      {:else if value}
        {@const v = value}
        <div class="flex shrink-0 flex-wrap items-center gap-2 border-b border-line bg-panel px-3 py-1.5">
          <span class="rounded bg-sunken px-1.5 py-px font-mono text-[11px] {typeColor[v.type] ?? 'text-fg-2'}">{v.type}</span>
          <span class="min-w-0 truncate font-mono text-sm font-medium" title={v.key}>{v.key}</span>
          <button class="icon-btn size-6" onclick={() => copyText(v.key)} title={t('kv.copyKey')} aria-label={t('kv.copyKey')}><Copy size={12} /></button>
          <span class="text-xs text-faint tabular-nums">{sizeText(v)}</span>
          {#if ttlEdit !== null}
            <form class="flex items-center gap-1" onsubmit={(e) => { e.preventDefault(); void saveTTL(); }}>
              <input class="input h-6 w-24 text-xs tabular-nums" bind:value={ttlEdit} inputmode="numeric" placeholder={t('kv.ttlPlaceholder')} aria-label={t('kv.ttl')} />
              <button class="btn h-6 text-xs">{t('common.save')}</button>
              <button type="button" class="btn h-6 text-xs" onclick={() => (ttlEdit = null)}>{t('common.cancel')}</button>
            </form>
          {:else}
            <button
              class="flex items-center gap-1 rounded px-1 text-xs text-fg-2 {writable ? 'hover:bg-hover' : 'cursor-default'}"
              title={t('kv.ttl')}
              disabled={!writable}
              onclick={() => (ttlEdit = v.ttl >= 0 ? String(Math.round(v.ttl / 1000)) : '')}
            >
              <Clock size={12} /> {v.ttl >= 0 ? ttlText(v.ttl) : t('kv.noTTL')}
            </button>
          {/if}
          <div class="flex-1"></div>
          {#if writable && writableTypes.includes(v.type) && !v.truncated && !v.binary}
            <button class="btn h-6 text-xs" onclick={startEdit}><Pencil size={12} /> {t('common.edit')}</button>
          {/if}
          {#if writable}
            <button class="btn h-6 text-xs hover:text-danger" onclick={() => removeKeys([v.key])}><Trash2 size={12} /> {t('common.delete')}</button>
          {/if}
        </div>
        {#if v.truncated}
          <p class="border-b border-line bg-warn-soft px-3 py-1 text-xs text-warn">{t('kv.truncated')}</p>
        {/if}
        <div class="min-h-0 flex-1 overflow-auto">
          {#if v.type === 'string'}
            {#if v.binary}<p class="px-3 pt-2 text-xs text-muted">{t('kv.binary')}</p>{/if}
            <pre class="p-3 font-mono text-xs break-all whitespace-pre-wrap">{v.value}</pre>
          {:else if v.type === 'hash'}
            <table class="w-full border-collapse text-xs">
              <thead class="sticky top-0 bg-panel"><tr><th class="h-7 border-b border-line px-3 text-left font-medium text-fg-2">{t('kv.field')}</th><th class="h-7 w-full border-b border-line px-3 text-left font-medium text-fg-2">{t('kv.value')}</th></tr></thead>
              <tbody>
                {#each Object.entries(v.value as Record<string, string>).sort(([a], [b]) => a.localeCompare(b)) as [f, val] (f)}
                  <tr class="border-b border-line-soft hover:bg-hover"><td class="h-7 px-3 font-mono whitespace-nowrap text-type-id">{f}</td><td class="h-7 px-3 font-mono break-all">{val}</td></tr>
                {/each}
              </tbody>
            </table>
          {:else if v.type === 'list' || v.type === 'set'}
            <table class="w-full border-collapse text-xs">
              <tbody>
                {#each v.value as string[] as item, i (i)}
                  <tr class="border-b border-line-soft hover:bg-hover">
                    {#if v.type === 'list'}<td class="h-7 w-12 px-3 text-right font-mono text-faint tabular-nums">{i}</td>{/if}
                    <td class="h-7 px-3 font-mono break-all">{item}</td>
                  </tr>
                {/each}
              </tbody>
            </table>
          {:else if v.type === 'zset'}
            <table class="w-full border-collapse text-xs">
              <thead class="sticky top-0 bg-panel"><tr><th class="h-7 border-b border-line px-3 text-right font-medium text-fg-2">{t('kv.score')}</th><th class="h-7 w-full border-b border-line px-3 text-left font-medium text-fg-2">{t('kv.member')}</th></tr></thead>
              <tbody>
                {#each v.value as ZMember[] as m, i (i)}
                  <tr class="border-b border-line-soft hover:bg-hover"><td class="h-7 px-3 text-right font-mono tabular-nums">{m.score}</td><td class="h-7 px-3 font-mono break-all">{m.member}</td></tr>
                {/each}
              </tbody>
            </table>
          {:else if v.type === 'stream'}
            {#each v.value as StreamEntry[] as e (e.id)}
              <div class="border-b border-line-soft">
                <div class="px-3 pt-1.5 font-mono text-[11px] text-type-id">{e.id}</div>
                <JsonTree value={e.fields} depth={1} />
              </div>
            {/each}
          {:else}
            <p class="p-4 text-sm text-muted">{t('kv.otherType', { type: v.type })}</p>
          {/if}
        </div>
      {:else}
        <p class="flex flex-1 items-center justify-center p-6 text-sm text-muted">{t('kv.pick')}</p>
      {/if}
    </div>
  </div>

  <!-- Commands -->
  <div class="flex h-48 shrink-0 flex-col border-t border-line">
    <div bind:this={consoleEl} class="min-h-0 flex-1 overflow-auto bg-sunken/40 px-3 py-1.5 font-mono text-xs">
      {#if !view.history.length}
        <p class="py-1 font-sans text-muted">{t('kv.consoleHint')}</p>
      {/if}
      {#each view.history as h, i (i)}
        <div class="py-0.5 text-fg-2"><span class="text-faint">db{db}&gt;</span> {h.command}</div>
        {#if h.error}
          <div class="pb-1 text-danger">{h.error}</div>
        {:else if h.reply !== null && typeof h.reply === 'object'}
          <div class="pb-1"><JsonTree value={h.reply} depth={1} /></div>
        {:else}
          <div class="pb-1 break-all whitespace-pre-wrap">{h.reply === null ? '(nil)' : String(h.reply)}</div>
        {/if}
      {/each}
    </div>
    <form class="flex items-center gap-2 border-t border-line bg-panel px-2 py-1.5" onsubmit={(e) => { e.preventDefault(); void runCommand(); }}>
      <SquareTerminal size={14} class="shrink-0 text-faint" />
      <input class="input h-[26px] flex-1 font-mono text-xs" bind:value={view.command} placeholder="HGETALL user:1" spellcheck="false" autocomplete="off" aria-label={t('kv.command')} />
      <button class="btn-primary h-[26px] text-xs" disabled={running || !view.command.trim()}>
        {#if running}<LoaderCircle size={12} class="animate-spin" />{/if}
        {t('vector.run')}
      </button>
    </form>
  </div>
</div>

{#if editor}
  <Modal title={editor.isNew ? t('kv.addTitle') : t('kv.editTitle', { key: editor.key })} onclose={() => (editor = null)} width="max-w-2xl">
    {#if editor.isNew}
      <div class="mb-2 grid grid-cols-[1fr_auto_auto] gap-2">
        <input class="input font-mono text-xs" bind:value={editor.key} placeholder={t('kv.key')} aria-label={t('kv.key')} spellcheck="false" />
        <select class="input w-auto text-xs" value={editor.type} onchange={(e) => changeType((e.target as HTMLSelectElement).value)} aria-label={t('kv.type')}>
          {#each writableTypes as ty (ty)}<option value={ty}>{ty}</option>{/each}
        </select>
        <input class="input w-28 text-xs" bind:value={editor.ttl} inputmode="numeric" placeholder={t('kv.ttlPlaceholder')} aria-label={t('kv.ttl')} />
      </div>
    {/if}
    <p class="mb-2 text-xs text-muted">{t(`kv.form_${editor.type}`)}{editor.isNew ? '' : ' ' + t('kv.replaceHint')}</p>
    <div class="h-72 overflow-hidden rounded-md border border-line">
      <JsonEditor bind:value={editor.text} onapply={save} oncancel={() => (editor = null)} />
    </div>
    {#snippet footer()}
      <button class="btn-outline" onclick={() => (editor = null)}>{t('common.cancel')}</button>
      <button class="btn-primary" onclick={save}>{t('vector.write')}</button>
    {/snippet}
  </Modal>
{/if}
