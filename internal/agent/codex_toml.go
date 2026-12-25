package agent

import (
	"bytes"
	"reflect"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

// The parsed document defines the desired semantics. Use the parser's source
// ranges for edits so quoted/dotted keys and multiline strings stay unambiguous.
func patchCodexConfigTOML(raw []byte, expected map[string]any, editModel bool, mcp []string) ([]byte, error) {
	fallback, err := toml.Marshal(expected)
	if err != nil {
		return nil, err
	}
	var normalized, actual map[string]any
	if err := toml.Unmarshal(fallback, &normalized); err != nil {
		return nil, err
	}
	managed := map[string]map[string]bool{"model_providers": {"yue": true}, "mcp_servers": {}}
	for _, slug := range mcp {
		managed["mcp_servers"][slug] = true
	}
	roots := map[string]bool{"model_provider": true}
	if editModel {
		roots["model"] = true
	}
	var out bytes.Buffer
	var section []string
	parents := map[string]bool{}
	cursor, rootEnd := 0, 0
	// Emit missing root keys before the first table.
	writeRoots := func() {
		for _, k := range []string{"model", "model_provider"} {
			if value, ok := normalized[k]; roots[k] && ok {
				if out.Len() > 0 && !bytes.HasSuffix(out.Bytes(), []byte("\n")) {
					out.WriteByte('\n')
				}
				line, _ := toml.Marshal(map[string]any{k: value})
				out.Write(line)
			}
		}
		clear(roots)
	}
	parser := unstable.Parser{KeepComments: true}
	parser.Reset(raw)
	for parser.NextExpression() {
		node := parser.Expression()
		if node.Kind == unstable.Comment {
			continue
		}
		var key []string
		var first, last int
		for it := node.Key(); it.Next(); {
			part := it.Node()
			if len(key) == 0 {
				first = int(part.Raw.Offset)
			}
			last = int(part.Raw.Offset + part.Raw.Length)
			key = append(key, string(part.Data))
		}
		start, end := int(node.Raw.Offset), int(node.Raw.Offset+node.Raw.Length)
		if node.Kind != unstable.KeyValue {
			section = key
			start = bytes.LastIndexByte(raw[:first], '\n') + 1
			end = last + bytes.IndexByte(raw[last:], ']') + 1
			if node.Kind == unstable.ArrayTable {
				end++
			}
			if len(roots) > 0 {
				// Keep leading documentation attached to the following user table.
				if rootEnd == 0 {
					rootEnd = start
				}
				out.Write(raw[cursor:rootEnd])
				cursor = rootEnd
				writeRoots()
			}
			if len(key) == 1 {
				parents[key[0]] = true
			}
		} else {
			if len(section) == 0 {
				rootEnd = len(raw)
				if i := bytes.IndexByte(raw[end:], '\n'); i >= 0 {
					rootEnd = end + i + 1
				}
			}
			key = append(section[:len(section):len(section)], key...)
		}
		var replacement []byte
		switch {
		case len(key) == 1 && roots[key[0]]:
			delete(roots, key[0])
			if value, ok := normalized[key[0]]; ok {
				line, _ := toml.Marshal(map[string]any{key[0]: value})
				replacement = bytes.TrimSuffix(line, []byte("\n"))
			}
		case len(key) >= 2 && managed[key[0]][key[1]]:
		// Drop only this managed header or assignment. Keep surrounding comments.
		case len(key) == 1 && node.Kind == unstable.KeyValue && len(managed[key[0]]) > 0:
			// A root inline table is closed to later subtable declarations.
			var buf bytes.Buffer
			if err := toml.NewEncoder(&buf).SetTablesInline(true).Encode(map[string]any{key[0]: normalized[key[0]]}); err != nil {
				return nil, err
			}
			replacement = bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
			parents[key[0]] = true
			delete(managed, key[0])
		default:
			continue
		}
		out.Write(raw[cursor:start])
		// TOML arrays and inline tables may contain comments on interior lines.
		if node.Kind == unstable.KeyValue {
			writeTOMLComments(&out, node.Value())
		}
		out.Write(replacement)
		cursor = end
		if len(replacement) == 0 {
			// Consume a removed line's terminator, but leave any inline comment.
			if rest := bytes.TrimLeft(raw[end:], " \t\r"); len(rest) > 0 && rest[0] == '\n' {
				cursor = len(raw) - len(rest) + 1
			}
		}
	}
	if parser.Error() != nil {
		return fallback, nil
	}
	out.Write(raw[cursor:])
	writeRoots()
	for _, parent := range []string{"model_providers", "mcp_servers"} {
		if len(managed[parent]) == 0 {
			continue
		}
		entries, ok := normalized[parent].(map[string]any)
		if !ok {
			continue
		}
		subset := map[string]any{}
		for k, v := range entries {
			if managed[parent][k] {
				subset[k] = v
			}
		}
		if len(subset) == 0 && (parents[parent] || len(entries) > 0) {
			continue
		}
		data, err := toml.Marshal(map[string]any{parent: subset})
		if err != nil {
			return nil, err
		}
		if len(subset) > 0 {
			data = bytes.TrimPrefix(data, []byte("["+parent+"]\n"))
		}
		if out.Len() > 0 && !bytes.HasSuffix(out.Bytes(), []byte("\n")) {
			out.WriteByte('\n')
		}
		// Do not accumulate generated blank lines between tables on re-sync.
		out.WriteString(strings.ReplaceAll(strings.TrimSpace(string(data)), "\n\n[", "\n["))
		out.WriteByte('\n')
	}
	patched := out.Bytes()
	if toml.Unmarshal(patched, &actual) != nil || !reflect.DeepEqual(actual, normalized) {
		return fallback, nil
	}
	return patched, nil
}

func writeTOMLComments(out *bytes.Buffer, node *unstable.Node) {
	if node.Kind == unstable.Comment {
		out.Write(node.Data)
		out.WriteByte('\n')
		return
	}
	for it := node.Children(); it.Next(); {
		writeTOMLComments(out, it.Node())
	}
}
