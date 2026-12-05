package fsx

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

// DumpJSON formats v as 2-space indented JSON keeping insertion order for registered maps.
func DumpJSON(v any) []byte {
	var b bytes.Buffer
	writeJSON(&b, v, "")
	b.WriteByte('\n')
	return b.Bytes()
}

func writeJSON(b *bytes.Buffer, v any, indent string) {
	inner := indent + "  "
	switch x := v.(type) {
	case map[string]any:
		keys := Keys(x)
		if len(keys) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteString("{\n")
		for i, k := range keys {
			if i > 0 {
				b.WriteString(",\n")
			}
			b.WriteString(inner)
			writeScalar(b, k)
			b.WriteString(": ")
			writeJSON(b, x[k], inner)
		}
		b.WriteString("\n" + indent + "}")
	case nil:
		b.WriteString("null")
	case json.Number:
		b.WriteString(x.String())
	default:
		rv := reflect.ValueOf(v)
		switch rv.Kind() {
		case reflect.Slice, reflect.Array:
			if rv.Len() == 0 {
				b.WriteString("[]")
				return
			}
			b.WriteString("[\n")
			for i := 0; i < rv.Len(); i++ {
				if i > 0 {
					b.WriteString(",\n")
				}
				b.WriteString(inner)
				writeJSON(b, rv.Index(i).Interface(), inner)
			}
			b.WriteString("\n" + indent + "]")
		case reflect.Map:
			m := map[string]any{}
			for _, k := range rv.MapKeys() {
				m[fmt.Sprint(k.Interface())] = rv.MapIndex(k).Interface()
			}
			writeJSON(b, m, indent)
		default:
			writeScalar(b, v)
		}
	}
}

func writeScalar(b *bytes.Buffer, v any) {
	var tmp bytes.Buffer
	enc := json.NewEncoder(&tmp)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	b.Write(bytes.TrimSuffix(tmp.Bytes(), []byte("\n")))
}

// ShellQuote is s as one POSIX shell word.
func ShellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
