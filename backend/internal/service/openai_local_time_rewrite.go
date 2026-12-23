package service

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Bound timezone lookups and JSON/XML traversal depth on the request hot path.
const (
	openAIClientClockMaxZones = 16
	openAIClientClockMaxDepth = 16
)

func (s *OpenAIGatewayService) resolveOpenAIRequestTimezone(ctx context.Context, account *Account) OpenAIRequestTimezoneResolution {
	if s != nil && s.requestTimezoneResolver != nil {
		return s.requestTimezoneResolver.Resolve(ctx, account)
	}
	return NewOpenAIRequestTimezoneResolver(nil, DefaultOpenAIRequestTimezone).Resolve(ctx, account)
}

// extractOpenAISessionAnchorMs extracts an immutable session creation timestamp
// (Unix ms) from the request's UUIDv7 session identifier so date-only
// <environment_context> blocks never mutate mid-session across proxy local
// midnight (preventing noon-CST Prompt Cache busting).
func extractOpenAISessionAnchorMs(c *gin.Context, account *Account, body []byte) int64 {
	if ms := codexUUIDv7Millis(codexClientSessionID(c)); ms > 0 {
		return ms
	}
	if ids := stagedCodexFingerprintIDs(c, account); ids != nil {
		if ms := codexUUIDv7Millis(ids.originalBodySessionID); ms > 0 {
			return ms
		}
		// Never fall back to converged ids.sessionID (account.CreatedAt); leave
		// date untouched when no immutable client UUIDv7 anchor is present.
		return 0
	}
	if ms := codexUUIDv7Millis(gjson.GetBytes(body, "client_metadata.session_id").String()); ms > 0 {
		return ms
	}
	if ms := codexUUIDv7Millis(gjson.GetBytes(body, "prompt_cache_key").String()); ms > 0 {
		return ms
	}
	return 0
}

// rewriteOpenAILocalTimeForAccount rewrites structured client timezone context
// (standalone <environment_context> XML blocks, structured JSON clock objects,
// and user_location.timezone fields) to match the account's proxy-exit timezone.
// Applies to BOTH Codex CLI and non-Codex inbound requests for OpenAI OAuth
// accounts while strictly skipping assistant/tool/function roles and NEVER
// touching user prose or code via raw-body regex.
func (s *OpenAIGatewayService) rewriteOpenAILocalTimeForAccount(ctx context.Context, c *gin.Context, account *Account, body []byte) []byte {
	if len(body) == 0 || account == nil || !account.IsOpenAIOAuthLike() {
		return body
	}
	if !bytes.Contains(body, []byte("environment_context")) &&
		!bytes.Contains(body, []byte("user_location")) &&
		!bytes.Contains(body, []byte("timezone")) &&
		!bytes.Contains(body, []byte("time_zone")) {
		return body
	}
	resolution := s.resolveOpenAIRequestTimezone(ctx, account)
	if resolution.Timezone == "" {
		return body
	}
	anchorMs := extractOpenAISessionAnchorMs(c, account, body)
	return rewriteOpenAILocalTimeContextWithAnchor(body, resolution.Timezone, anchorMs)
}

// rewriteOpenAILocalTimeContext rewrites structured client local-time metadata
// in body to targetTimezone without mutating date-only <current_date> blocks
// (cache-stable default when no immutable session UUIDv7 anchor is available).
func rewriteOpenAILocalTimeContext(body []byte, targetTimezone string) []byte {
	return rewriteOpenAILocalTimeContextWithAnchor(body, targetTimezone, 0)
}

// rewriteOpenAILocalTimeContextWithAnchor rewrites structured client local-time
// metadata in body to targetTimezone. When sessionAnchorMs > 0 (from an immutable
// session UUIDv7), date-only <environment_context> blocks convert <current_date>
// relative to that fixed session instant; when sessionAnchorMs <= 0, only
// <timezone> is rewritten so Turn 1 remains 100% Prompt-Cache-stable across
// local midnight. Never performs raw-body regex replacement.
func rewriteOpenAILocalTimeContextWithAnchor(body []byte, targetTimezone string, sessionAnchorMs int64) []byte {
	targetTimezone = NormalizeOpenAIRequestTimezone(targetTimezone)
	if len(body) == 0 || targetTimezone == "" || !gjson.ValidBytes(body) {
		return body
	}
	if !bytes.Contains(body, []byte("environment_context")) &&
		!bytes.Contains(body, []byte("user_location")) &&
		!bytes.Contains(body, []byte("timezone")) &&
		!bytes.Contains(body, []byte("time_zone")) {
		return body
	}

	projection := openAIClientClockProjection{
		targetName:      targetTimezone,
		sessionAnchorMs: sessionAnchorMs,
	}
	var edits []openAILocalTimeEdit
	var visit func(gjson.Result, int)
	visit = func(node gjson.Result, depth int) {
		if depth > openAIClientClockMaxDepth {
			return
		}
		if node.Type == gjson.String {
			if !strings.Contains(node.Raw, "environment_context") {
				return
			}
			// Only a standalone <environment_context>...</environment_context> block
			// represents client runtime context. Quoted XML inside prose/code is data.
			trimmed := strings.TrimSpace(node.Str)
			if strings.HasPrefix(trimmed, "<environment_context>") && strings.HasSuffix(trimmed, "</environment_context>") {
				next := projection.environment(node.Str)
				if next != node.Str {
					edits = append(edits, openAILocalTimeEdit{
						start: node.Index,
						end:   node.Index + len(node.Raw),
						value: encodeJSONStringNoHTML(next),
					})
				}
			}
			return
		}
		if node.Type != gjson.JSON {
			return
		}
		if !strings.Contains(node.Raw, "timezone") && !strings.Contains(node.Raw, "time_zone") {
			return
		}
		if node.IsArray() {
			node.ForEach(func(_, item gjson.Result) bool {
				visit(item, depth+1)
				return true
			})
			return
		}
		// Never rewrite assistant, tool, or function outputs.
		switch node.Get("role").Str {
		case "assistant", "tool", "function":
			return
		}
		if strings.Contains(node.Raw, `"current_time"`) && node.Get("current_time").Type == gjson.String {
			edits = projection.appendJSONClock(edits, node)
		}
		node.ForEach(func(key, value gjson.Result) bool {
			switch key.Str {
			case "input", "messages", "content", "text", "instructions", "metadata", "client_metadata", "environment_context", "response":
				visit(value, depth+1)
			}
			return true
		})
	}

	visit(gjson.ParseBytes(body), 0)
	next := body
	if len(edits) != 0 {
		slices.SortFunc(edits, func(a, b openAILocalTimeEdit) int { return a.start - b.start })
		var out bytes.Buffer
		out.Grow(len(body))
		end := 0
		for _, edit := range edits {
			if edit.start < end || edit.end < edit.start || edit.end > len(body) {
				return body
			}
			out.Write(body[end:edit.start])
			out.WriteString(edit.value)
			end = edit.end
		}
		out.Write(body[end:])
		next = out.Bytes()
	}

	if bytes.Contains(next, []byte("user_location")) {
		next, _ = rewriteOpenAIUserLocationTimezones(next, targetTimezone)
	}
	return next
}

type openAILocalTimeEdit struct {
	start, end int
	value      string
}

func encodeJSONStringNoHTML(value string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(value)
	out := buf.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return string(out)
}

func openAILocalTimeField(name string) int {
	switch name {
	case "current_date", "local_date":
		return 0
	case "current_time":
		return 1
	case "timezone", "time_zone":
		return 2
	default:
		return -1
	}
}

type openAIClientClockProjection struct {
	targetName      string
	target          *time.Location
	zones           map[string]*time.Location
	sessionAnchorMs int64
}

func (p *openAIClientClockProjection) loadLocations(sourceTimezone string) (*time.Location, *time.Location, bool) {
	if (sourceTimezone != "UTC" && sourceTimezone != "GMT" && !strings.Contains(sourceTimezone, "/")) ||
		sourceTimezone == p.targetName || len(sourceTimezone) > 128 {
		return nil, nil, false
	}
	if p.zones == nil {
		p.target, _ = time.LoadLocation(p.targetName)
		p.zones = make(map[string]*time.Location)
	}
	if p.target == nil {
		return nil, nil, false
	}
	source, known := p.zones[sourceTimezone]
	if !known {
		if len(p.zones) >= openAIClientClockMaxZones {
			return nil, nil, false
		}
		source, _ = time.LoadLocation(sourceTimezone)
		p.zones[sourceTimezone] = source
	}
	if source == nil {
		return nil, nil, false
	}
	return source, p.target, true
}

func (p *openAIClientClockProjection) appendJSONClock(edits []openAILocalTimeEdit, node gjson.Result) []openAILocalTimeEdit {
	var fields [3]gjson.Result
	valid := true
	node.ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "current_date", "current_time", "timezone":
			index := openAILocalTimeField(key.Str)
			if fields[index].Exists() || value.Type != gjson.String {
				valid = false
				return false
			}
			fields[index] = value
		}
		return true
	})
	if !valid || !fields[0].Exists() || !fields[1].Exists() || !fields[2].Exists() {
		return edits
	}
	clock, ok := p.convertInstant(fields[0].Str, fields[1].Str, fields[2].Str)
	if !ok {
		return edits
	}
	for i, field := range fields {
		if clock[i] != field.Str {
			edits = append(edits, openAILocalTimeEdit{
				start: field.Index,
				end:   field.Index + len(field.Raw),
				value: encodeJSONStringNoHTML(clock[i]),
			})
		}
	}
	return edits
}

func (p *openAIClientClockProjection) environment(block string) string {
	decoder := xml.NewDecoder(strings.NewReader(block))
	var fields [3]string
	var starts [3]int
	var order []int
	depth := 0
	rootSeen := false
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return block
		}
		switch token := token.(type) {
		case xml.StartElement:
			if depth >= openAIClientClockMaxDepth {
				return block
			}
			if depth == 0 {
				if rootSeen || token.Name.Local != "environment_context" {
					return block
				}
				rootSeen = true
			}
			index := openAILocalTimeField(token.Name.Local)
			if depth != 1 || index < 0 {
				depth++
				continue
			}
			if fields[index] != "" || token.Name.Space != "" || len(token.Attr) != 0 {
				return block
			}
			start := int(decoder.InputOffset())
			leaf, err := decoder.Token()
			if err != nil {
				return block
			}
			text, ok := leaf.(xml.CharData)
			if !ok || len(text) == 0 || len(text) > 256 {
				return block
			}
			value := string(text)
			end, err := decoder.Token()
			if err != nil || end != token.End() {
				return block
			}
			raw := block[start:int(decoder.InputOffset())]
			// Plain leaf only: reject nested markup or XML entities that shift byte offsets.
			if raw != value+"</"+token.Name.Local+">" {
				return block
			}
			fields[index] = strings.TrimSpace(value)
			if fields[index] == "" {
				return block
			}
			starts[index] = start + strings.Index(value, fields[index])
			order = append(order, index)
		case xml.EndElement:
			depth--
		}
	}

	// Must have a valid <timezone> (or <time_zone>) leaf to rewrite.
	if fields[2] == "" {
		return block
	}

	var replacements [3]string
	switch {
	case fields[0] != "" && fields[1] != "":
		// Full clock: exact instant-preserving conversion.
		clock, ok := p.convertInstant(fields[0], fields[1], fields[2])
		if !ok {
			return block
		}
		replacements = clock
	case fields[1] == "":
		// Date + timezone or timezone-only (standard Codex CLI <environment_context>).
		source, target, ok := p.loadLocations(fields[2])
		if !ok {
			return block
		}
		replacements[0] = fields[0]
		replacements[2] = target.String()
		// Anchor date conversion strictly to the immutable session UUIDv7 timestamp
		// (never live time.Now(), which would flip Turn 1's <current_date> at proxy
		// local midnight / noon CST and invalidate 100% of upstream Prompt Cache).
		if p.sessionAnchorMs > 0 && fields[0] != "" && len(fields[0]) == len(time.DateOnly) {
			if _, parseErr := time.Parse(time.DateOnly, fields[0]); parseErr == nil {
				anchor := time.UnixMilli(p.sessionAnchorMs)
				if fields[0] == anchor.In(source).Format(time.DateOnly) {
					replacements[0] = anchor.In(target).Format(time.DateOnly)
				}
			}
		}
	default:
		// Time without date cannot preserve instant safely; rewrite timezone only if valid.
		_, target, ok := p.loadLocations(fields[2])
		if !ok {
			return block
		}
		replacements[1] = fields[1]
		replacements[2] = target.String()
	}

	var out strings.Builder
	end := 0
	for _, index := range order {
		offset := starts[index]
		out.WriteString(block[end:offset])
		out.WriteString(replacements[index])
		end = offset + len(fields[index])
	}
	out.WriteString(block[end:])
	return out.String()
}

// convertInstant converts a (YYYY-MM-DD, HH:MM:SS, sourceTZ) triple to targetTZ
// only when the civil time resolves to a unique, unambiguous source instant
// (rejecting DST gaps and DST fall-back overlaps).
func (p *openAIClientClockProjection) convertInstant(date, clock, sourceTimezone string) ([3]string, bool) {
	var none [3]string
	if len(date) != len(time.DateOnly) || len(clock) != len(time.TimeOnly) {
		return none, false
	}
	source, target, ok := p.loadLocations(sourceTimezone)
	if !ok {
		return none, false
	}
	wall := date + " " + clock
	stamp, err := time.ParseInLocation(time.DateTime, wall, source)
	if err != nil || stamp.Format(time.DateTime) != wall {
		return none, false
	}
	_, offset := stamp.Zone()
	start, end := stamp.ZoneBounds()
	overlaps := func(boundary time.Time) bool {
		_, adjacent := boundary.In(source).Zone()
		return adjacent != offset && stamp.Add(time.Duration(offset-adjacent)*time.Second).Format(time.DateTime) == wall
	}
	if (!start.IsZero() && overlaps(start.Add(-time.Second))) || (!end.IsZero() && overlaps(end)) {
		return none, false
	}
	local := stamp.In(target)
	return [3]string{local.Format(time.DateOnly), local.Format(time.TimeOnly), target.String()}, true
}

func rewriteOpenAIUserLocationTimezones(body []byte, tzName string) ([]byte, bool) {
	if tzName == "" || !gjson.ValidBytes(body) {
		return body, false
	}
	next := body
	changed := false

	rewriteObject := func(parentPath string) {
		tzPath := parentPath + ".timezone"
		node := gjson.GetBytes(next, tzPath)
		if !node.Exists() || node.Type != gjson.String {
			return
		}
		if strings.TrimSpace(node.String()) == tzName {
			return
		}
		updated, err := sjson.SetBytes(next, tzPath, tzName)
		if err != nil {
			return
		}
		next = updated
		changed = true
		// Remove conflicting geo sibling fields (e.g. country=CN, city=Beijing)
		// whenever timezone is rewritten so geo and timezone never contradict.
		for _, geoField := range [...]string{"country", "region", "city"} {
			geoPath := parentPath + "." + geoField
			if gjson.GetBytes(next, geoPath).Exists() {
				if deleted, delErr := sjson.DeleteBytes(next, geoPath); delErr == nil {
					next = deleted
				}
			}
		}
	}

	rewriteObject("web_search_options.user_location.approximate")
	rewriteObject("web_search_options.user_location")
	rewriteObject("user_location.approximate")
	rewriteObject("user_location")

	tools := gjson.GetBytes(next, "tools")
	if tools.IsArray() {
		for i := range tools.Array() {
			prefix := fmt.Sprintf("tools.%d", i)
			rewriteObject(prefix + ".user_location.approximate")
			rewriteObject(prefix + ".user_location")
		}
	}
	return next, changed
}
