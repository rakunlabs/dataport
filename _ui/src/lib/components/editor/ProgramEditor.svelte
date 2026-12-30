<script lang="ts">
  // A CodeMirror editor for the Starlark programs of notebook cells. The
  // language is close enough to Python for its highlighting.
  import { onDestroy, onMount } from 'svelte';
  import { Compartment, EditorState } from '@codemirror/state';
  import { EditorView, keymap, drawSelection, highlightActiveLine, lineNumbers } from '@codemirror/view';
  import { defaultKeymap, history, historyKeymap, indentWithTab } from '@codemirror/commands';
  import { syntaxHighlighting, bracketMatching, indentOnInput, indentUnit } from '@codemirror/language';
  import { autocompletion, closeBrackets, closeBracketsKeymap, completionKeymap, type CompletionContext } from '@codemirror/autocomplete';
  import { python } from '@codemirror/lang-python';
  import { editorTheme, highlight } from '@/lib/components/editor/editorSetup';
  import type { EditorOptions } from '@/lib/helper/editorOptions';

  let { value, reads = [], calls = [], readonly = false, options, onchange, onrun, onsave }: {
    value: string;
    // Cells named in ctx.cells and ctx.run.
    reads?: string[];
    calls?: string[];
    readonly?: boolean;
    options: EditorOptions;
    onchange: (v: string) => void;
    onrun: () => void;
    onsave: () => void;
  } = $props();

  let host: HTMLDivElement;
  let view: EditorView | undefined;
  const locked = new Compartment();
  const look = new Compartment();

  const members: Record<string, string[]> = {
    ctx: ['cells', 'data', 'user', 'run', 'batches', 'state', 'save_state', 'email'],
    csv: ['encode', 'decode'],
    json: ['encode', 'decode', 'indent'],
    regex: ['matches', 'find_all', 'replace'],
    html: ['escape'],
  };
  function complete(c: CompletionContext) {
    const cell = c.matchBefore(/ctx\.(cells\[|(?:run|batches)\()["'][\w-]*/);
    if (cell) {
      const quote = cell.text.search(/["']/);
      return { from: cell.from + quote + 1, options: (cell.text.includes('cells') ? reads : calls).map((label) => ({ label, type: 'variable' })) };
    }
    const member = c.matchBefore(/\b(ctx|csv|json|regex|html)\.\w*/);
    if (!member) return null;
    const name = member.text.split('.')[0];
    return { from: member.from + name.length + 1, options: members[name].map((label) => ({ label, type: 'function' })) };
  }

  const appearance = (o: EditorOptions) =>
    EditorView.theme({ '&': { fontSize: `${o.fontSize}px` }, '.cm-scroller': { fontFamily: o.fontFamily, lineHeight: String(o.lineHeight) } });

  onMount(() => {
    view = new EditorView({
      parent: host,
      state: EditorState.create({
        doc: value,
        extensions: [
          keymap.of([
            { key: 'Mod-Enter', run: () => (onrun(), true) },
            { key: 'Mod-s', run: () => (onsave(), true) },
            ...closeBracketsKeymap,
            ...completionKeymap,
            ...defaultKeymap,
            ...historyKeymap,
            indentWithTab,
          ]),
          lineNumbers(),
          history(),
          drawSelection(),
          highlightActiveLine(),
          indentOnInput(),
          bracketMatching(),
          closeBrackets(),
          indentUnit.of('    '),
          python(),
          autocompletion({ override: [complete] }),
          syntaxHighlighting(highlight),
          editorTheme,
          locked.of(EditorState.readOnly.of(readonly)),
          look.of(appearance(options)),
          EditorView.updateListener.of((u) => {
            if (u.docChanged && u.state.doc.toString() !== value) onchange(u.state.doc.toString());
          }),
        ],
      }),
    });
  });
  $effect(() => {
    const v = value;
    if (view && v !== view.state.doc.toString()) view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: v } });
  });
  $effect(() => {
    const effects = [locked.reconfigure(EditorState.readOnly.of(readonly)), look.reconfigure(appearance(options))];
    view?.dispatch({ effects });
  });
  onDestroy(() => view?.destroy());
</script>

<div class="program-editor h-full min-h-0" bind:this={host}></div>

<style>
  .program-editor {
    --cm-keyword: #0033b3;
    --cm-string: #067d17;
    --cm-number: #1750eb;
    --cm-comment: #8c8c8c;
    --cm-type: #871094;
    --cm-punct: #080808;
    --cm-ident: #000000;
    --cm-active-line: #2f6be60a;
    --cm-selection: #a6d2ff;
    --cm-bracket: #93d9d9;
    --cm-match: #edebfc;
  }
  .program-editor :global(.cm-editor) {
    height: 100%;
  }
  :global(.dark) .program-editor {
    --cm-keyword: #cf8e6d;
    --cm-string: #6aab73;
    --cm-number: #2aacb8;
    --cm-comment: #7a7e85;
    --cm-type: #c77dbb;
    --cm-punct: #bcbec4;
    --cm-ident: #bcbec4;
    --cm-active-line: #ffffff0a;
    --cm-selection: #214283;
    --cm-bracket: #43454a;
    --cm-match: #373b39;
  }
</style>
