package weaviate

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"sync"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

const maxMetadataPropertyCache = 2048

// The m_ prefix also lets embedding replacements preserve this proof when
// copying physical metadata from an earlier anchor.
const personsCoverageProperty = "m_persons_projected"

var personsProperty = computeMetadataProperty(corpus.PersonsField, "string_array", false)

type metadataPropertyKey struct {
	name    string
	typ     string
	rangeV1 bool
}

var (
	metadataPropertyCacheMu sync.RWMutex
	metadataPropertyCache   = make(map[metadataPropertyKey]string, 64)
)

func computeMetadataProperty(name, typ string, rangeV1 bool) string {
	if rangeV1 {
		// Domain separation cannot collide with a valid legacy logical name.
		return "m_" + content.Hash([]byte(name + "\x00" + typ + "\x00range_v1"))[:32]
	}
	return "m_" + content.Hash([]byte(name + "\x00" + typ))[:32]
}

func cachedMetadataProperty(name, typ string, rangeV1 bool) string {
	key := metadataPropertyKey{name: name, typ: typ, rangeV1: rangeV1}
	metadataPropertyCacheMu.RLock()
	prop, ok := metadataPropertyCache[key]
	metadataPropertyCacheMu.RUnlock()
	if ok {
		return prop
	}

	prop = computeMetadataProperty(name, typ, rangeV1)

	metadataPropertyCacheMu.Lock()
	if existing, ok := metadataPropertyCache[key]; ok {
		metadataPropertyCacheMu.Unlock()
		return existing
	}
	if len(metadataPropertyCache) >= maxMetadataPropertyCache {
		clear(metadataPropertyCache)
	}
	metadataPropertyCache[key] = prop
	metadataPropertyCacheMu.Unlock()
	return prop
}

// A logical name and type identify a private property; different types in
// different Corpora never share a physical schema property.
func metadataProperty(field corpus.Field) string {
	return cachedMetadataProperty(field.Name, field.Type, false)
}
func metadataString(value string) string { return content.Hash([]byte(value)) }
func metadataValue(value any, typ string) any {
	switch typ {
	case "string":
		return metadataString(value.(string))
	case "string_array":
		items := value.([]string)
		out := make([]string, len(items))
		for i, v := range items {
			out[i] = metadataString(v)
		}
		return out
	}
	return value
}
func metadataSchema(f corpus.Field) map[string]any {
	name := metadataProperty(f)
	typ := map[string]string{"string": "text", "string_array": "text[]", "datetime": "date", "number": "number", "boolean": "boolean"}[f.Type]
	property := map[string]any{"name": name, "dataType": []string{typ}, "indexFilterable": true, "indexSearchable": false}
	if f.Type == "string" || f.Type == "string_array" {
		property["tokenization"] = "field"
	}
	return property
}

// projectedMetadataFields keeps schema creation, writes and explicit gRPC
// property selection on the same generation-specific field set.
func projectedMetadataFields(g content.Generation) []corpus.Field {
	fields := corpus.FilterFields(g.Fields)
	if !g.PersonsProjected {
		fields = slices.DeleteFunc(fields, func(f corpus.Field) bool { return f.Name == corpus.PersonsField })
	}
	return fields
}

// A cache avoids schema reads on each Version; concurrent processes reconcile
// duplicate property creation by reading the collection again.
func (s *Store) ensureMetadata(ctx context.Context, g content.Generation) error {
	if !g.MetadataProjected {
		return nil
	}
	var props []map[string]any
	if g.PersonsProjected {
		props = append(props, map[string]any{"name": personsCoverageProperty, "dataType": []string{"boolean"}, "indexFilterable": true})
	}
	for _, f := range projectedMetadataFields(g) {
		p := metadataSchema(f)
		p["name"] = metadataPropertyFor(g, f)
		if g.ItemKeywordsProjected && (f.Type == "datetime" || f.Type == "number") {
			p["indexRangeFilters"] = true
		}
		props = append(props, p)
	}
	return s.ensureProperties(ctx, g.Collection, props)
}
func metadataPropertyFor(g content.Generation, f corpus.Field) string {
	// Keep the existing number property name so previously projected
	// values remain available through Weaviate's filterable index.
	return cachedMetadataProperty(f.Name, f.Type, g.ItemKeywordsProjected && f.Type == "datetime")
}
func metadataConditionFor(g content.Generation, f corpus.TypedFilter) filter {
	return metadataCondition(f, metadataPropertyFor(g, corpus.Field{Name: f.Field, Type: f.Type}))
}

func metadataCondition(f corpus.TypedFilter, name string) filter {
	key := map[string]string{"string": "valueText", "string_array": "valueText", "datetime": "valueDate", "number": "valueNumber", "boolean": "valueBoolean"}[f.Type]
	condition := func(operator pb.Filters_Operator, value any) filter {
		if f.Type == "string" || f.Type == "string_array" {
			value = metadataString(value.(string))
		}
		return filter{operator: operator, field: name, jsonKey: key, value: value}
	}
	var operands []filter
	if len(f.AnyOf) > 0 {
		var values []filter
		for _, v := range f.AnyOf {
			values = append(values, condition(pb.Filters_OPERATOR_EQUAL, v))
		}
		if len(values) == 1 {
			operands = append(operands, values[0])
		} else {
			operands = append(operands, or(values...))
		}
	}
	if f.Gte != "" {
		operands = append(operands, condition(pb.Filters_OPERATOR_GREATER_THAN_EQUAL, f.Gte))
	}
	if f.Lte != "" {
		operands = append(operands, condition(pb.Filters_OPERATOR_LESS_THAN_EQUAL, f.Lte))
	}
	if r := f.NumberRange; r != nil {
		if r.Gte != nil {
			operands = append(operands, condition(pb.Filters_OPERATOR_GREATER_THAN_EQUAL, *r.Gte))
		}
		if r.Lte != nil {
			operands = append(operands, condition(pb.Filters_OPERATOR_LESS_THAN_EQUAL, *r.Lte))
		}
	}
	if len(operands) == 1 {
		return operands[0]
	}
	return and(operands...)
}

// sameMetadata reports whether two property values produce identical JSON
// encodings, avoiding json.Marshal on the scalar and slice types projected
// into Weaviate while preserving nil, nil-vs-empty slice, and numeric
// equality semantics.
func sameMetadata(stored, want any) bool {
	if stored == nil {
		return isJSONNull(want)
	}
	if want == nil {
		return isJSONNull(stored)
	}
	switch a := stored.(type) {
	case string:
		switch b := want.(type) {
		case string:
			return a == b
		case bool, []string, []any,
			int, int8, int16, int32, int64,
			uint, uint8, uint16, uint32, uint64, uintptr,
			float32, float64:
			return false
		}
	case bool:
		switch b := want.(type) {
		case bool:
			return a == b
		case string, []string, []any,
			int, int8, int16, int32, int64,
			uint, uint8, uint16, uint32, uint64, uintptr,
			float32, float64:
			return false
		}
	case float64:
		switch b := want.(type) {
		case float64:
			return sameFloat64(a, b)
		case int:
			return sameFloat64Int64(a, int64(b))
		case int64:
			return sameFloat64Int64(a, b)
		case float32:
			return sameFloat32Float64(b, a)
		case string, bool, []string, []any:
			return false
		default:
			if nb := classifyNumber(want); nb.kind != numNone {
				return sameNumbers(numVal{kind: numFloat64, f64: a}, nb)
			}
		}
	case []string:
		switch b := want.(type) {
		case []string:
			return sameStringSlices(a, b)
		case []any:
			return sameStringAndAnySlice(a, b)
		case string, bool,
			int, int8, int16, int32, int64,
			uint, uint8, uint16, uint32, uint64, uintptr,
			float32, float64:
			return false
		}
	case []any:
		switch b := want.(type) {
		case []string:
			return sameStringAndAnySlice(b, a)
		case []any:
			return sameAnySlices(a, b)
		case string, bool,
			int, int8, int16, int32, int64,
			uint, uint8, uint16, uint32, uint64, uintptr,
			float32, float64:
			return false
		}
	case int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64, uintptr,
		float32:
		switch want.(type) {
		case string, bool, []string, []any:
			return false
		default:
			if nb := classifyNumber(want); nb.kind != numNone {
				return sameNumbers(classifyNumber(stored), nb)
			}
		}
	}
	return sameMetadataJSON(stored, want)
}

func sameMetadataJSON(stored, want any) bool {
	a, _ := json.Marshal(stored)
	b, _ := json.Marshal(want)
	return bytes.Equal(a, b)
}

func isJSONNull(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case []string:
		return x == nil
	case []any:
		return x == nil
	case string, bool,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64, uintptr,
		float32, float64:
		return false
	default:
		return sameMetadataJSON(nil, v)
	}
}

func sameStringSlices(a, b []string) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	if len(a) > 0 && &a[0] == &b[0] {
		return true
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sameStringAndAnySlice(a []string, b []any) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i, s := range a {
		if bs, ok := b[i].(string); ok {
			if s != bs {
				return false
			}
			continue
		}
		if !sameMetadata(s, b[i]) {
			return false
		}
	}
	return true
}

func sameAnySlices(a, b []any) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		if !sameMetadata(a[i], b[i]) {
			return false
		}
	}
	return true
}

type numKind uint8

const (
	numNone numKind = iota
	numInt
	numUint
	numFloat32
	numFloat64
)

type numVal struct {
	kind numKind
	i    int64
	u    uint64
	f32  float32
	f64  float64
}

func classifyNumber(v any) numVal {
	switch x := v.(type) {
	case float64:
		return numVal{kind: numFloat64, f64: x}
	case int:
		return numVal{kind: numInt, i: int64(x)}
	case int64:
		return numVal{kind: numInt, i: x}
	case int32:
		return numVal{kind: numInt, i: int64(x)}
	case int16:
		return numVal{kind: numInt, i: int64(x)}
	case int8:
		return numVal{kind: numInt, i: int64(x)}
	case uint:
		return numVal{kind: numUint, u: uint64(x)}
	case uint64:
		return numVal{kind: numUint, u: x}
	case uint32:
		return numVal{kind: numUint, u: uint64(x)}
	case uint16:
		return numVal{kind: numUint, u: uint64(x)}
	case uint8:
		return numVal{kind: numUint, u: uint64(x)}
	case uintptr:
		return numVal{kind: numUint, u: uint64(x)}
	case float32:
		return numVal{kind: numFloat32, f32: x}
	default:
		return numVal{}
	}
}

func sameNumbers(a, b numVal) bool {
	switch a.kind {
	case numInt:
		switch b.kind {
		case numInt:
			return a.i == b.i
		case numUint:
			return a.i >= 0 && uint64(a.i) == b.u
		case numFloat32:
			return sameFloat32Int64(b.f32, a.i)
		case numFloat64:
			return sameFloat64Int64(b.f64, a.i)
		}
	case numUint:
		switch b.kind {
		case numInt:
			return b.i >= 0 && a.u == uint64(b.i)
		case numUint:
			return a.u == b.u
		case numFloat32:
			return sameFloat32Uint64(b.f32, a.u)
		case numFloat64:
			return sameFloat64Uint64(b.f64, a.u)
		}
	case numFloat32:
		switch b.kind {
		case numInt:
			return sameFloat32Int64(a.f32, b.i)
		case numUint:
			return sameFloat32Uint64(a.f32, b.u)
		case numFloat32:
			return sameFloat32(a.f32, b.f32)
		case numFloat64:
			return sameFloat32Float64(a.f32, b.f64)
		}
	case numFloat64:
		switch b.kind {
		case numInt:
			return sameFloat64Int64(a.f64, b.i)
		case numUint:
			return sameFloat64Uint64(a.f64, b.u)
		case numFloat32:
			return sameFloat32Float64(b.f32, a.f64)
		case numFloat64:
			return sameFloat64(a.f64, b.f64)
		}
	}
	return false
}

func isFinite64(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0)
}

func sameFloat64(a, b float64) bool {
	fa, fb := isFinite64(a), isFinite64(b)
	if !fa || !fb {
		return !fa && !fb
	}
	return math.Float64bits(a) == math.Float64bits(b)
}

func sameFloat32(a, b float32) bool {
	fa, fb := isFinite64(float64(a)), isFinite64(float64(b))
	if !fa || !fb {
		return !fa && !fb
	}
	return math.Float32bits(a) == math.Float32bits(b)
}

// appendMetadataJSONFloat formats a finite float identically to encoding/json.
func appendMetadataJSONFloat(dst []byte, f float64, bits int) []byte {
	abs := math.Abs(f)
	fmtByte := byte('f')
	if abs != 0 {
		if bits == 64 && (abs < 1e-6 || abs >= 1e21) || bits == 32 && (float32(abs) < 1e-6 || float32(abs) >= 1e21) {
			fmtByte = 'e'
		}
	}
	dst = strconv.AppendFloat(dst, f, fmtByte, -1, bits)
	if fmtByte == 'e' {
		n := len(dst)
		if n >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst
}

const (
	maxExactIntFloat64 = 1 << 53
	maxExactIntFloat32 = 1 << 24
)

func sameFloat64Int64(f float64, i int64) bool {
	if !isFinite64(f) {
		return false
	}
	if f >= -maxExactIntFloat64 && f <= maxExactIntFloat64 {
		if f == 0 && math.Signbit(f) {
			return false
		}
		return math.Trunc(f) == f && int64(f) == i
	}
	if f < -1e21 || f >= 1e21 {
		return false
	}
	var bufF, bufI [64]byte
	return bytes.Equal(appendMetadataJSONFloat(bufF[:0], f, 64), strconv.AppendInt(bufI[:0], i, 10))
}

func sameFloat64Uint64(f float64, u uint64) bool {
	if !isFinite64(f) || f < 0 || f >= 1e21 {
		return false
	}
	if f <= maxExactIntFloat64 {
		if f == 0 && math.Signbit(f) {
			return false
		}
		return math.Trunc(f) == f && uint64(f) == u
	}
	var bufF, bufU [64]byte
	return bytes.Equal(appendMetadataJSONFloat(bufF[:0], f, 64), strconv.AppendUint(bufU[:0], u, 10))
}

func sameFloat32Int64(f float32, i int64) bool {
	f64 := float64(f)
	if !isFinite64(f64) {
		return false
	}
	if f >= -maxExactIntFloat32 && f <= maxExactIntFloat32 {
		if f == 0 && math.Signbit(f64) {
			return false
		}
		return math.Trunc(f64) == f64 && int64(f64) == i
	}
	if f < -1e21 || f >= 1e21 {
		return false
	}
	var bufF, bufI [64]byte
	return bytes.Equal(appendMetadataJSONFloat(bufF[:0], f64, 32), strconv.AppendInt(bufI[:0], i, 10))
}

func sameFloat32Uint64(f float32, u uint64) bool {
	f64 := float64(f)
	if !isFinite64(f64) || f < 0 || f >= 1e21 {
		return false
	}
	if f <= maxExactIntFloat32 {
		if f == 0 && math.Signbit(f64) {
			return false
		}
		return math.Trunc(f64) == f64 && uint64(f64) == u
	}
	var bufF, bufU [64]byte
	return bytes.Equal(appendMetadataJSONFloat(bufF[:0], f64, 32), strconv.AppendUint(bufU[:0], u, 10))
}

func sameFloat32Float64(a float32, b float64) bool {
	a64 := float64(a)
	fa, fb := isFinite64(a64), isFinite64(b)
	if !fa || !fb {
		return !fa && !fb
	}
	var bufA, bufB [64]byte
	return bytes.Equal(appendMetadataJSONFloat(bufA[:0], a64, 32), appendMetadataJSONFloat(bufB[:0], b, 64))
}
