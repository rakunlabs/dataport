package notebook

import (
	"context"
	"errors"
	"fmt"
	htmltemplate "html/template"
	"reflect"
	"strings"
	"text/template"
	"text/template/parse"
)

// maxTextBytes bounds a rendered text.
const maxTextBytes = 256 << 10

// RenderText executes a template of plain text, such as an email. It has the
// functions of the other templates and may range over lists, one deep. A
// missing value prints nothing, or is an error when strict.
func RenderText(ctx context.Context, text string, values map[string]any, strict bool) (string, error) {
	missing := "missingkey=default"
	if strict {
		missing = "missingkey=error"
	}
	funcs := TemplateFuncs()
	funcs["boundedList"] = boundedList
	t, err := template.New("text").Option(missing).Funcs(funcs).Parse(text)
	if err != nil {
		return "", err
	}
	if len(t.Templates()) > 1 {
		return "", errors.New("template definitions are not supported")
	}
	if t.Tree == nil {
		return "", nil
	}
	if err := checkText(t.Tree.Root, false); err != nil { //nolint:staticcheck
		return "", err
	}
	b := &boundedBuffer{limit: maxTextBytes, ctx: ctx, what: "text"}
	if err := t.Execute(b, values); err != nil {
		return "", err
	}
	return strings.ReplaceAll(b.String(), "<no value>", ""), nil
}

// RenderHTML is RenderText for HTML: every printed value is escaped for the
// place it lands in, so it shows as text and adds no markup.
func RenderHTML(ctx context.Context, text string, values map[string]any, strict bool) (string, error) {
	missing := "missingkey=default"
	if strict {
		missing = "missingkey=error"
	}
	funcs := TemplateFuncs()
	funcs["boundedList"] = boundedList
	t, err := htmltemplate.New("html").Option(missing).Funcs(funcs).Parse(text)
	if err != nil {
		return "", err
	}
	if len(t.Templates()) > 1 {
		return "", errors.New("template definitions are not supported")
	}
	if t.Tree == nil {
		return "", nil
	}
	if err := checkText(t.Tree.Root, false); err != nil {
		return "", err
	}
	b := &boundedBuffer{limit: maxTextBytes, ctx: ctx, what: "text"}
	if err := t.Execute(b, values); err != nil {
		return "", err
	}
	return b.String(), nil
}

// boundedList passes on what a range may walk; numbers and functions could
// go on forever.
func boundedList(v any) (any, error) {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Invalid:
		return []any{}, nil
	case reflect.Slice, reflect.Array, reflect.Map:
		if rv.Len() > 10000 {
			return nil, errors.New("template range exceeds 10000 values")
		}
		return v, nil
	}
	return nil, fmt.Errorf("range requires a list or object, not %T", v)
}

func checkText(n parse.Node, inRange bool) error {
	branch := func(p *parse.PipeNode, list, other *parse.ListNode, inRange bool) error {
		if err := checkPipe(p); err != nil {
			return err
		}
		if err := checkText(list, inRange); err != nil {
			return err
		}
		return checkText(other, inRange)
	}
	switch n := n.(type) {
	case *parse.ListNode:
		if n == nil {
			return nil
		}
		for _, child := range n.Nodes {
			if err := checkText(child, inRange); err != nil {
				return err
			}
		}
	case *parse.ActionNode:
		return checkPipe(n.Pipe)
	case *parse.IfNode:
		return branch(n.Pipe, n.List, n.ElseList, inRange)
	case *parse.WithNode:
		return branch(n.Pipe, n.List, n.ElseList, inRange)
	case *parse.RangeNode:
		if inRange {
			return errors.New("nested template ranges are not supported")
		}
		if err := branch(n.Pipe, n.List, n.ElseList, true); err != nil {
			return err
		}
		n.Pipe.Cmds = append(n.Pipe.Cmds, &parse.CommandNode{NodeType: parse.NodeCommand, Args: []parse.Node{parse.NewIdentifier("boundedList")}})
	case *parse.TemplateNode:
		return errors.New("recursive templates are not supported")
	}
	return nil
}
