package notebook

import (
	"context"
	"strings"
	"testing"
)

func TestRenderHTML(t *testing.T) {
	values := map[string]any{"name": "<b>&x</b>", "url": "javascript:alert(1)", "none": nil, "list": []any{1, 2}}
	got, err := RenderHTML(context.Background(), `<p>{{ .name }}{{ .none }}</p><a href="{{ .url }}">x</a>{{ range .list }}<i>{{ . }}</i>{{ end }}`, values, true)
	if err != nil || !strings.HasPrefix(got, "<p>&lt;b&gt;&amp;x&lt;/b&gt;</p>") || strings.Contains(got, "javascript:") || !strings.HasSuffix(got, "<i>1</i><i>2</i>") {
		t.Fatal(got, err)
	}
	for _, text := range []string{"{{ .typo }}", "{{ call .name }}", "{{ range .list }}{{ range $.list }}{{ end }}{{ end }}", "{{ define \"x\" }}{{ end }}", "<a href='{{ .name }}"} {
		if got, err := RenderHTML(context.Background(), text, values, true); err == nil {
			t.Errorf("%s gave %q", text, got)
		}
	}
}

func TestRenderText(t *testing.T) {
	values := map[string]any{"name": "Ada", "n": 1 << 40, "list": []any{map[string]any{"a": 1}, map[string]any{"a": 2}}, "none": nil}
	for text, want := range map[string]string{
		"{{ .name | upper }}{{ .none }}!":                                        "ADA!",
		"{{ range .list }}{{ if ne .a 1 }}[{{ .a }}]{{ end }}{{ end }}":          "[2]",
		"{{ range $i, $x := .list }}{{ $i }}={{ $x.a }} {{ else }}none{{ end }}": "0=1 1=2 ",
		"{{ range .none }}x{{ else }}none{{ end }}":                              "none",
	} {
		if got, err := RenderText(context.Background(), text, values, true); err != nil || got != want {
			t.Errorf("%s: %q %v", text, got, err)
		}
	}
	for _, text := range []string{
		"{{ range .n }}{{ end }}", "{{ range 9000000000 }}{{ end }}", "{{ range .list }}{{ range $.list }}{{ end }}{{ end }}",
		"{{ .typo }}", "{{ define \"x\" }}{{ end }}", "{{ call .name }}", "{{ .name",
	} {
		if got, err := RenderText(context.Background(), text, values, true); err == nil {
			t.Errorf("%s gave %q", text, got)
		}
	}
	if got, err := RenderText(context.Background(), "a{{ .typo }}b", values, false); err != nil || got != "ab" {
		t.Fatal(got, err)
	}
	if _, err := RenderText(context.Background(), strings.Repeat("x", maxTextBytes+1), values, false); err == nil {
		t.Fatal("no limit")
	}
}
