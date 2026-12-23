package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"unicode/utf16"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Turn metadata is also used as an HTTP header, including when carried in WS JSON.

// codexTurnMetadataKeyOrder mirrors official CodexTurnMetadataPayload's Rust serde
// field declaration order (codex-rs/core/src/responses_metadata.rs, all fields
// skip_serializing_if=none). Unknown keys come from #[serde(flatten)] BTreeMap
// (lexicographical order, appended after declared struct fields).
var codexTurnMetadataKeyOrder = [...]string{
	"guardian_recorded_items",
	"installation_id",
	"session_id",
	"thread_id",
	"agent_name",
	"turn_id",
	"window_id",
	"window_number",
	"context_window_id",
	"request_kind",
	"history_initialization",
	"forked_from_thread_id",
	"forked_from_ordinal_exclusive",
	"parent_thread_id",
	"parent_turn_id",
	"root_turn_id",
	"subagent_kind",
	"thread_source",
	"turn_trigger",
	"sandbox",
	"sandbox_mode",
	"auto_review_enabled",
	"node_repl_auto_review_required",
	"node_repl_disabled",
	"workspaces",
	"tool_namespaces_info",
	"turn_started_at_unix_ms",
	"history_ingest_requested",
	"analytics_enabled",
	"compaction",
}

// codexJSONShape describes the deterministic wire key order for a Rust serde
// struct or BTreeMap nested inside x-codex-turn-metadata.
type codexJSONShape struct {
	order  []string
	fields map[string]string
	values string
}

var codexJSONShapes = map[string]codexJSONShape{
	"": {
		order: codexTurnMetadataKeyOrder[:],
		fields: map[string]string{
			"workspaces":           "workspaces",
			"tool_namespaces_info": "tool_namespaces_info",
			"compaction":           "compaction",
		},
	},
	"workspaces":           {values: "workspace"},
	"workspace":            {order: []string{"associated_remote_urls", "latest_git_commit_hash", "has_changes"}, fields: map[string]string{"associated_remote_urls": "remote_urls"}},
	"remote_urls":          {},
	"tool_namespaces_info": {values: "namespace"},
	"namespace":            {order: []string{"name", "functions"}, fields: map[string]string{"functions": "functions"}},
	"functions":            {values: "function"},
	"function":             {order: []string{"name", "direct", "code_mode_name", "deferred", "source"}},
	"compaction":           {order: []string{"trigger", "reason", "implementation", "phase", "strategy"}},
}

// orderedCodexJSONKeys emits declared struct fields in Rust serde order first,
// followed by any unknown flattened keys in lexicographical order.
func orderedCodexJSONKeys(object map[string]any, order []string) []string {
	keys := make([]string, 0, len(object))
	seen := make(map[string]struct{}, len(order))
	for _, key := range order {
		if _, exists := object[key]; exists {
			keys = append(keys, key)
			seen[key] = struct{}{}
		}
	}
	rest := make([]string, 0, len(object)-len(seen))
	for key := range object {
		if _, ok := seen[key]; !ok {
			rest = append(rest, key)
		}
	}
	sort.Strings(rest)
	return append(keys, rest...)
}

// writeCodexJSONString escapes only JSON syntax-required characters without HTML
// escaping (&, <, > remain literal). Non-ASCII and DEL (0x7f) are escaped by
// escapeCodexNonASCII.
func writeCodexJSONString(buf *bytes.Buffer, value string) {
	buf.WriteByte('"')
	start := 0
	for i := 0; i < len(value); i++ {
		switch b := value[i]; b {
		case '"', '\\':
			buf.WriteString(value[start:i])
			buf.WriteByte('\\')
			buf.WriteByte(b)
			start = i + 1
		case '\b':
			buf.WriteString(value[start:i])
			buf.WriteString(`\b`)
			start = i + 1
		case '\f':
			buf.WriteString(value[start:i])
			buf.WriteString(`\f`)
			start = i + 1
		case '\n':
			buf.WriteString(value[start:i])
			buf.WriteString(`\n`)
			start = i + 1
		case '\r':
			buf.WriteString(value[start:i])
			buf.WriteString(`\r`)
			start = i + 1
		case '\t':
			buf.WriteString(value[start:i])
			buf.WriteString(`\t`)
			start = i + 1
		default:
			if b < 0x20 {
				buf.WriteString(value[start:i])
				fmt.Fprintf(buf, `\u%04x`, b)
				start = i + 1
			}
		}
	}
	buf.WriteString(value[start:])
	buf.WriteByte('"')
}

// writeCodexJSONLeaf encodes a scalar or slice without HTML escaping (& < >).
func writeCodexJSONLeaf(buf *bytes.Buffer, value any) error {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return err
	}
	out := encoded.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	buf.Write(out)
	return nil
}

func writeCodexJSONObject(buf *bytes.Buffer, object map[string]any, kind string) error {
	shape := codexJSONShapes[kind]
	keys := orderedCodexJSONKeys(object, shape.order)
	buf.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		writeCodexJSONString(buf, key)
		buf.WriteByte(':')
		child, ok := object[key].(map[string]any)
		if !ok {
			if err := writeCodexJSONLeaf(buf, object[key]); err != nil {
				return err
			}
			continue
		}
		childKind := shape.fields[key]
		if childKind == "" {
			childKind = shape.values
		}
		if err := writeCodexJSONObject(buf, child, childKind); err != nil {
			return err
		}
	}
	buf.WriteByte('}')
	return nil
}

// escapeCodexNonASCII escapes bytes >= 0x7f (DEL and non-ASCII Unicode) to
// lowercase \uXXXX (UTF-16 surrogate pairs for runes > 0xffff), guaranteeing
// HTTP-header-safe printable ASCII while leaving &, <, > unescaped.
func escapeCodexNonASCII(raw []byte) []byte {
	for i, b := range raw {
		if b < 0x7f {
			continue
		}
		out := make([]byte, 0, len(raw)+16)
		out = append(out, raw[:i]...)
		appendEscape := func(r rune) {
			const hex = "0123456789abcdef"
			out = append(out, '\\', 'u', hex[r>>12&15], hex[r>>8&15], hex[r>>4&15], hex[r&15])
		}
		for _, r := range string(raw[i:]) {
			switch {
			case r < 0x7f:
				out = append(out, byte(r))
			case r <= 0xffff:
				appendEscape(r)
			default:
				high, low := utf16.EncodeRune(r)
				appendEscape(high)
				appendEscape(low)
			}
		}
		return out
	}
	return raw
}

func marshalCodexTurnMetadata(metadata map[string]any) ([]byte, error) {
	if metadata == nil {
		return []byte("{}"), nil
	}
	var buf bytes.Buffer
	if err := writeCodexJSONObject(&buf, metadata, ""); err != nil {
		return nil, err
	}
	return escapeCodexNonASCII(buf.Bytes()), nil
}

// decodeCodexMetadataObject decodes a JSON metadata object with decoder.UseNumber()
// so int64 timestamps (e.g. turn_started_at_unix_ms) never lose precision to float64.
func decodeCodexMetadataObject(raw string, target *map[string]any) error {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err != nil {
			return err
		}
		return errors.New("multiple JSON values in Codex metadata")
	}
	return nil
}

func decodeCodexTurnMetadata(raw string) (map[string]any, error) {
	var metadata map[string]any
	err := decodeCodexMetadataObject(raw, &metadata)
	return metadata, err
}

func marshalCodexTurnMetadataValue(value any) (string, error) {
	var buf bytes.Buffer
	if child, ok := value.(map[string]any); ok {
		if err := writeCodexJSONObject(&buf, child, ""); err != nil {
			return "", err
		}
	} else {
		if err := writeCodexJSONLeaf(&buf, value); err != nil {
			return "", err
		}
	}
	return string(escapeCodexNonASCII(buf.Bytes())), nil
}

// rewriteCodexTurnMetadataJSON replaces only selected top-level fields while
// preserving the caller's original key order, int64 numbers, unknown fields,
// and non-HTML escaping. If raw is invalid/non-object and rebuildInvalid is
// true, rebuilds a minimal object in official Rust serde key order.
func rewriteCodexTurnMetadataJSON(raw string, rebuildInvalid bool, updates func(map[string]any) map[string]any) string {
	original := raw
	var metadata map[string]any
	invalid := !json.Valid([]byte(raw)) || decodeCodexMetadataObject(raw, &metadata) != nil || metadata == nil
	if invalid {
		if !rebuildInvalid {
			return original
		}
		fields := updates(map[string]any{})
		if len(fields) == 0 {
			return "{}"
		}
		rebuilt, err := marshalCodexTurnMetadata(fields)
		if err != nil {
			return original
		}
		return string(rebuilt)
	}

	fields := updates(metadata)
	if len(fields) == 0 {
		return original
	}

	encoded := make(map[string]string, len(fields))
	for name, value := range fields {
		next, err := marshalCodexTurnMetadataValue(value)
		if err != nil {
			return original
		}
		encoded[name] = next
	}

	out := make([]byte, 0, len(raw))
	offset := 0
	seen := make(map[string]bool, len(fields))
	gjson.Parse(raw).ForEach(func(key, value gjson.Result) bool {
		name := key.String()
		next, ok := encoded[name]
		if !ok {
			return true
		}
		seen[name] = true
		if text, ok := fields[name].(string); ok && value.Type == gjson.String && value.Str == text {
			return true
		}
		out = append(out, raw[offset:value.Index]...)
		out = append(out, next...)
		offset = value.Index + len(value.Raw)
		return true
	})
	out = append(out, raw[offset:]...)
	next := string(out)

	// Append any newly added keys in deterministic Rust serde order.
	missing := make(map[string]any)
	for name, value := range fields {
		if !seen[name] {
			missing[name] = value
		}
	}
	for _, name := range orderedCodexJSONKeys(missing, codexTurnMetadataKeyOrder[:]) {
		var err error
		next, err = sjson.SetRaw(next, name, encoded[name])
		if err != nil {
			return original
		}
	}
	return string(escapeCodexNonASCII([]byte(next)))
}
