<script lang="ts">
  import { drag } from '@/lib/helper/drag';
  import { storedGet, storedSet } from '@/lib/helper/storage';
  import { t } from '@/lib/i18n/index.svelte';
  import { Boxes, FileJson, FilePlus2, Lock, ChevronsRight } from '@lucide/svelte';
  import TopBar from '@/lib/components/workspace/TopBar.svelte';
  import Sidebar from '@/lib/components/workspace/Sidebar.svelte';
  import TabBar from '@/lib/components/workspace/TabBar.svelte';
  import QueryTab from '@/lib/components/workspace/QueryTab.svelte';
  import TableTab from '@/lib/components/table/TableTab.svelte';
  import RightPanel from '@/lib/components/workspace/RightPanel.svelte';
  import AssistantPanel from '@/lib/components/workspace/AssistantPanel.svelte';
  import { assistant, assistantAvailable, setAssistantWidth } from '@/lib/stores/assistant.svelte';
  import Settings from '@/pages/Settings.svelte';
  import DiagramTab from '@/lib/components/docs/DiagramTab.svelte';
  import DocsTab from '@/lib/components/docs/DocsTab.svelte';
  import DocsHub from '@/lib/components/docs/DocsHub.svelte';
  import ProcessesTab from '@/lib/components/server/ProcessesTab.svelte';
  import VectorTab from '@/lib/components/vector/VectorTab.svelte';
  import DocumentTab from '@/lib/components/document/DocumentTab.svelte';
  import KeyValueTab from '@/lib/components/keyvalue/KeyValueTab.svelte';
  import UsersTab from '@/lib/components/server/UsersTab.svelte';
  import DbIcon from '@/lib/components/ui/DbIcon.svelte';
  import Notebooks from '@/lib/components/notebook/Notebooks.svelte';
  import NotebookTab from '@/lib/components/notebook/NotebookTab.svelte';
  import { session } from '@/lib/stores/session.svelte';
  import { activeTab, isSQL, isDocument, loadSchemas, openQueryTab, startWorkspace, toggle, ws, workspaceConnections } from '@/lib/stores/workspace.svelte';

  let sidebarWidth = $state(Number(storedGet('dataport.sidebar')) || 264);
  // A collapsed sidebar leaves a thin strip with the button that opens it.
  let collapsed = $state(storedGet('dataport.sidebar.collapsed') === '1');

  function setCollapsed(v: boolean) {
    collapsed = v;
    try {
      localStorage.setItem('dataport.sidebar.collapsed', v ? '1' : '0');
    } catch {
      // The choice then lasts for this page only.
    }
  }

  $effect(() => {
    if (session.user) void startWorkspace(session.user.id);
  });

  const tab = $derived(activeTab());

  // The assistant's panel is resized from its left edge.
  function resizeAssistant(e: PointerEvent) {
    const w0 = assistant.width;
    let w = w0;
    drag(e, (dx) => (assistant.width = w = Math.min(760, Math.max(300, w0 - dx))), () => setAssistantWidth(w));
  }

  function resize(e: PointerEvent) {
    const w0 = sidebarWidth;
    drag(e, (dx) => (sidebarWidth = Math.min(560, Math.max(200, w0 + dx))), () => storedSet('dataport.sidebar', String(sidebarWidth)));
  }
</script>

<div class="flex h-full flex-col">
  <TopBar />

  <div class="relative flex min-h-0 flex-1">
    {#if collapsed}
      <div class="flex w-9 shrink-0 flex-col border-r border-line bg-panel">
        <div class="pane-head items-center justify-center">
          <button class="icon-btn size-6" onclick={() => setCollapsed(false)} title={t('sidebar.expand')} aria-label={t('sidebar.expand')} aria-expanded="false">
            <ChevronsRight size={15} />
          </button>
        </div>
      </div>
    {:else}
      <div class="shrink-0 border-r border-line" style="width:{sidebarWidth}px">
        <Sidebar oncollapse={() => setCollapsed(true)} />
      </div>
      <div class="relative z-10 -ml-[3px] w-[5px] shrink-0 cursor-col-resize transition-colors hover:bg-accent/50" onpointerdown={resize} role="separator" aria-orientation="vertical"></div>
    {/if}

    <main class="flex min-w-0 flex-1 flex-col overflow-hidden bg-bg">
      {#if ws.tabs.length}
        <TabBar />
      {/if}

      <div class="min-h-0 flex-1">
        {#if tab}
          {#key tab.id}
            {#if tab.kind === 'notebooks'}
              <Notebooks />
            {:else if tab.kind === 'docsHub'}
              <DocsHub />
            {:else if tab.kind === 'notebook'}
              <NotebookTab {tab} />
            {:else if tab.kind === 'query'}
              <QueryTab {tab} />
            {:else if tab.kind === 'settings'}
              <Settings />
            {:else if tab.kind === 'diagram'}
              <DiagramTab {tab} />
            {:else if tab.kind === 'docs'}
              <DocsTab {tab} />
            {:else if tab.kind === 'processes'}
              <ProcessesTab {tab} />
            {:else if tab.kind === 'users'}
              <UsersTab {tab} />
            {:else if tab.kind === 'vector'}
              <VectorTab {tab} />
            {:else if tab.kind === 'document'}
              <DocumentTab {tab} />
            {:else if tab.kind === 'keyvalue'}
              <KeyValueTab {tab} />
            {:else}
              <TableTab {tab} />
            {/if}
          {/key}
        {:else}
          <div class="flex h-full items-center justify-center bg-bg px-6">
            <div class="w-full max-w-[460px]">
              <h2 class="text-base font-semibold">
                {session.user?.display_name ? t('welcome.titleName', { name: session.user.display_name }) : t('welcome.title')}
              </h2>
              <p class="mt-1 text-sm text-muted">{t('welcome.body')}</p>

              {#if workspaceConnections().length}
                <div class="mt-5 overflow-hidden rounded-lg border border-line">
                  {#each workspaceConnections() as c (c.id)}
                    <button
                      class="flex h-9 w-full items-center gap-2.5 border-b border-line-soft px-3 text-left text-sm last:border-0 hover:bg-hover"
                      onclick={() => {
                        // Vector and document databases have no SQL; their collections open in the tree.
                        if (isSQL(c)) return openQueryTab(c.id);
                        toggle(c.id, true);
                        void loadSchemas(c.id, 'failed');
                      }}
                    >
                      <DbIcon type={c.db_type} />
                      <span class="min-w-0 flex-1 truncate">{c.name}</span>
                      {#if c.production}<span class="pill-prod">{t('conn.prodShort')}</span>{/if}
                      {#if c.read_only}<span class="pill-ro"><Lock size={10} /> {t('conn.readOnlyShort')}</span>{/if}
                      {#if isDocument(c)}
                        <span class="flex items-center gap-1 text-xs text-muted"><FileJson size={13} /> {t('vector.browse')}</span>
                      {:else if !isSQL(c)}
                        <span class="flex items-center gap-1 text-xs text-muted"><Boxes size={13} /> {t('vector.browse')}</span>
                      {:else}
                        <span class="flex items-center gap-1 text-xs text-muted"><FilePlus2 size={13} /> {t('app.newQuery')}</span>
                      {/if}
                    </button>
                  {/each}
                </div>
              {/if}

              <dl class="mt-5 grid grid-cols-[auto_1fr] gap-x-4 gap-y-1.5 text-xs text-muted">
                <dt><span class="kbd">Ctrl</span> <span class="kbd">Enter</span></dt>
                <dd>{t('welcome.keyRun')}</dd>
                <dt><span class="kbd">Ctrl</span> <span class="kbd">\</span></dt>
                <dd>{t('welcome.keyRunNewResult')}</dd>
                <dt><span class="kbd">Ctrl</span> <span class="kbd">Shift</span> <span class="kbd">Enter</span></dt>
                <dd>{t('welcome.keyRunCurrent')}</dd>
                <dt><span class="kbd">Ctrl</span> <span class="kbd">S</span></dt>
                <dd>{t('welcome.keySave')}</dd>
                <dt><span class="kbd">Enter</span> / <span class="kbd">F2</span></dt>
                <dd>{t('welcome.keyEdit')}</dd>
                <dt><span class="kbd">Ctrl</span> <span class="kbd">Space</span></dt>
                <dd>{t('welcome.keySuggest')}</dd>
              </dl>
            </div>
          </div>
        {/if}
      </div>
    </main>

    {#if ws.rightPanel}
      <div class="w-80 shrink-0 border-l border-line">
        <RightPanel />
      </div>
    {/if}

    <!-- The assistant floats over the right edge of the workspace, so the
         editor keeps its width while it is open. -->
    <!-- Minimized, it folds up to its header at the top right. -->
    {#if assistant.open && assistantAvailable()}
      <div
        class="absolute top-0 right-0 z-30 flex max-w-[calc(100%-2rem)] shadow-dialog {assistant.minimized ? 'h-9 overflow-hidden rounded-bl-lg border-b border-line' : 'bottom-0'}"
        style="width:{assistant.width}px"
      >
        <div class="w-[5px] shrink-0 border-l border-line bg-panel {assistant.minimized ? '' : 'cursor-col-resize transition-colors hover:bg-accent/50'}" onpointerdown={assistant.minimized ? undefined : resizeAssistant} role="separator" aria-orientation="vertical"></div>
        <div class="min-w-0 flex-1 bg-panel">
          <AssistantPanel />
        </div>
      </div>
    {/if}
  </div>
</div>
