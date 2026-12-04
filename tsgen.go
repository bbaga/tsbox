package tsbox

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"
)

// declarations renders the named functions as TypeScript declarations: what
// you put in the tool description so the model knows the API it can call.
func (r *Registry) declarations(names []string) string {
	g := &tsGen{defs: map[string]string{}}
	var api strings.Builder
	api.WriteString("declare const api: {\n")
	for _, name := range names {
		f := r.funcs[name]
		in := g.typeOf(f.inType)
		out := g.typeOf(f.outType)
		if f.Doc != "" {
			api.WriteString("  /** " + strings.ReplaceAll(f.Doc, "*/", "* /") + " */\n")
		}
		fmt.Fprintf(&api, "  %s(input: %s): Promise<%s>;\n", name, in, out)
	}
	api.WriteString("};\n")

	keys := make([]string, 0, len(g.defs))
	for k := range g.defs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(g.defs[k])
		b.WriteString("\n")
	}
	b.WriteString(api.String())
	return b.String()
}

type tsGen struct{ defs map[string]string }

var timeType = reflect.TypeFor[time.Time]()

func (g *tsGen) typeOf(t reflect.Type) string {
	if t == timeType {
		return "string /* RFC 3339 */"
	}
	switch t.Kind() {
	case reflect.Pointer:
		return g.typeOf(t.Elem()) + " | null"
	case reflect.Bool:
		return "boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return "number"
	case reflect.String:
		return "string"
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return "string /* base64 */"
		}
		elem := g.typeOf(t.Elem())
		if strings.Contains(elem, "|") || strings.Contains(elem, "/*") {
			elem = "(" + elem + ")"
		}
		return elem + "[]"
	case reflect.Map:
		return "Record<string, " + g.typeOf(t.Elem()) + ">"
	case reflect.Struct:
		if t.Name() == "" {
			return g.structBody(t, "")
		}
		if _, seen := g.defs[t.Name()]; !seen {
			g.defs[t.Name()] = "" // reserve first: handles recursive types
			g.defs[t.Name()] = "interface " + t.Name() + " " + g.structBody(t, "") + "\n"
		}
		return t.Name()
	default:
		return "unknown"
	}
}

func (g *tsGen) structBody(t reflect.Type, indent string) string {
	var b strings.Builder
	b.WriteString("{\n")
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		optional := ""
		if strings.Contains(opts, "omitempty") || strings.Contains(opts, "omitzero") {
			optional = "?"
		}
		if doc := f.Tag.Get("doc"); doc != "" {
			fmt.Fprintf(&b, "%s  /** %s */\n", indent, doc)
		}
		fmt.Fprintf(&b, "%s  %s%s: %s;\n", indent, name, optional, g.typeOf(f.Type))
	}
	b.WriteString(indent + "}")
	return b.String()
}
