package content

import (
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// SegmentText is the searchable text a projection indexes for one segment.
type SegmentText struct{ Title, Body string }

// ProjectionText derives each segment's projected text from the Version's
// canonical source view (see sourceResolver) and a generation's pinned
// retrieval fields. Without search mappings it is exactly the segment title
// and canonical segment text.
//
// A search field named corpus.TitleField replaces the projected title. Every
// other search field is placed once per Version, after the canonical text of
// the first (title-bearing) segment, so a long Record does not multiply its
// term frequency. Excerpts and vectors stay canonical: a hit may match on
// mapped text that its canonical excerpt does not contain. Missing or
// mistyped values contribute nothing and are counted as skipped.
func ProjectionText(v Version, seg Segmentation, fields []corpus.Field) ([]SegmentText, int) {
	out := make([]SegmentText, len(seg.Segments))
	for i, p := range seg.Segments {
		out[i] = SegmentText{Title: p.Title, Body: p.Text}
	}
	if len(fields) == 0 || len(out) == 0 {
		return out, 0
	}
	r := sourceResolver{v: &v}
	skipped, title, extra := 0, "", []string{}
	for _, f := range fields {
		if !f.Searchable() {
			continue
		}
		text, ok := fieldText(&r, f)
		if !ok {
			skipped++
			continue
		}
		if f.Name == corpus.TitleField {
			title = text
		} else {
			extra = append(extra, text)
		}
	}
	if title != "" {
		for i := range out {
			out[i].Title = title
		}
	}
	if len(extra) > 0 {
		first := 0
		for i, p := range seg.Segments {
			if p.Derivation.Ordinal < seg.Segments[first].Derivation.Ordinal {
				first = i
			}
		}
		out[first].Body = strings.Join(append([]string{out[first].Body}, extra...), "\n\n")
	}
	return out, skipped
}

// sourceResolver resolves mapping pointers against the canonical source view
// of a Version: the JSON object {"manifest", "extensions", "provenance"} as
// json.Unmarshal would decode it. It never materializes that whole view. A
// /provenance pointer walks Provenance directly, an /extensions/<ns>/data
// pointer walks that namespace's Data directly, and only a pointer that
// addresses the Manifest or another part of Extensions encodes that one
// section, once per resolver. Values are normalized to their JSON-decoded form
// only where they are not already in it, so results match the canonical view.
type sourceResolver struct {
	v                       *Version
	manifest, extensions    any
	manifestOK, extensionOK bool
	manifestDone, extDone   bool
}

func (r *sourceResolver) resolve(pointer string) (any, bool) {
	tokens, ok := corpus.PointerTokens(pointer)
	if !ok {
		return nil, false
	}
	switch tokens[0] {
	case "provenance":
		return pointerValue(r.v.Provenance, tokens[1:])
	case "extensions":
		if len(tokens) >= 3 && tokens[2] == "data" && exactKey(tokens[1]) {
			ext, found := r.v.Extensions[tokens[1]]
			if !found {
				return nil, false
			}
			return pointerValue(ext.Data, tokens[3:])
		}
		if !r.extDone {
			r.extensions, r.extensionOK = jsonView(r.v.Extensions)
			r.extDone = true
		}
		if !r.extensionOK {
			return nil, false
		}
		return pointerValue(r.extensions, tokens[1:])
	case "manifest":
		if !r.manifestDone {
			r.manifest, r.manifestOK = jsonView(r.v.Manifest)
			r.manifestDone = true
		}
		if !r.manifestOK {
			return nil, false
		}
		return pointerValue(r.manifest, tokens[1:])
	}
	return nil, false
}

// partTexts is the non-empty canonical text of the Manifest Parts a
// PartRole field selects, read from the Parts without encoding the Manifest.
func (r *sourceResolver) partTexts(f corpus.Field) []string {
	var values []string
	for _, p := range r.v.Manifest.Parts {
		if jsonString(p.Role) != f.PartRole || !strings.HasPrefix(jsonString(p.Key), f.PartKeyPrefix) {
			continue
		}
		if text := jsonString(p.Content.Text); text != "" {
			values = append(values, text)
		}
	}
	return values
}

func fieldValue(r *sourceResolver, f corpus.Field) (any, bool) {
	if f.PartRole != "" {
		texts := r.partTexts(f)
		if f.Type == "string_array" {
			var values []any
			for _, text := range texts {
				values = append(values, text)
			}
			return values, len(values) > 0
		}
		return strings.Join(texts, "\n\n"), len(texts) > 0
	}
	node, ok := r.resolve(f.SourcePointer)
	if !ok {
		return "", false
	}
	if f.ValuePointer != "" {
		items, yes := node.([]any)
		if !yes {
			return "", false
		}
		tokens, valid := corpus.PointerTokens(f.ValuePointer)
		var values []any
		for _, item := range items {
			if !valid {
				break
			}
			selected, found := pointerValue(item, tokens)
			if !found {
				continue
			}
			switch value := selected.(type) {
			case string:
				values = append(values, value)
			case []any:
				values = append(values, value...)
			}
		}
		node = values
	}
	return node, true
}

func fieldText(r *sourceResolver, f corpus.Field) (string, bool) {
	node, ok := fieldValue(r, f)
	if !ok {
		return "", false
	}
	switch f.Type {
	case "string":
		s, ok := node.(string)
		return s, ok && s != ""
	case "string_array":
		items, ok := node.([]any)
		if !ok || len(items) == 0 {
			return "", false
		}
		values := make([]string, len(items))
		for i, item := range items {
			s, ok := item.(string)
			if !ok {
				return "", false
			}
			values[i] = s
		}
		return strings.Join(values, "\n"), true
	}
	return "", false
}

// ItemFields supplies default canonical text mappings unless a configured field
// replaces them. Text comes from canonical Parts, independently of chunking.
func ItemFields(fields []corpus.Field) []corpus.Field {
	two := 2
	out := []corpus.Field{{Name: "title", PartRole: "title", Type: "string", Roles: []string{"search"}, Boost: &two}}
	for _, role := range []string{"body", "caption", "transcript"} {
		out = append(out, corpus.Field{Name: role, PartRole: role, Type: "string", Roles: []string{"search"}})
	}
	for _, f := range fields {
		if !f.Searchable() {
			continue
		}
		replaced := false
		for i := range out {
			if out[i].Name == f.Name {
				out[i] = f
				replaced = true
			}
		}
		if !replaced {
			out = append(out, f)
		}
	}
	return out
}

// ItemText is each logical field's text, indexed once for a Version. Its values never come from embedding/model text.
func ItemText(v Version, fields []corpus.Field) map[string]string {
	out := map[string]string{}
	r := sourceResolver{v: &v}
	for _, f := range ItemFields(fields) {
		if text, ok := fieldText(&r, f); ok {
			out[f.Name] = text
		}
	}

	return out
}
