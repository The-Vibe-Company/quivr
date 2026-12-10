package plugins

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// subscriptionPerfReferenceCheck is CheckSubscriptionOutput as it was before
// the single-pass scanner: the parity oracle of the tests and the baseline of
// the benchmarks.
func subscriptionPerfReferenceCheck(raw []byte, request SubscriptionRequestView, m *Manifest) []Issue {
	if limit := SubscriptionMaxResponseBytes(m); len(raw) > limit {
		return []Issue{{Code: CodeResponseTooLarge, Message: fmt.Sprintf("the response is %d bytes; the limit is %d (declared max_response_bytes, capped by the engine at %d)", len(raw), limit, EngineMaxResponseBytes)}}
	}
	instance, err := decodeInstance(raw)
	if err != nil {
		return []Issue{{Code: CodeSchema, Message: "not JSON: " + err.Error()}}
	}
	semantic := subscriptionPerfReferenceEvidenceIssues(instance, request)
	schemaIssues, err := validateAgainst("subscription-response.schema.json", instance)
	if err != nil {
		return []Issue{{Code: CodeSchema, Message: err.Error()}}
	}
	issues := append(semantic, withoutCovered(schemaIssues, semantic)...)
	if len(issues) > 0 {
		return issues
	}
	var response struct {
		Decisions []SubscriptionDecision `json:"decisions"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return []Issue{{Code: CodeSchema, Path: "/decisions", Message: err.Error()}}
	}
	requested := map[string]bool{}
	for _, id := range request.EvaluationIDs {
		requested[id] = true
	}
	answered := map[string]bool{}
	for i, d := range response.Decisions {
		path := fmt.Sprintf("/decisions/%d", i)
		switch {
		case !requested[d.ID]:
			issues = append(issues, Issue{Code: CodeUnknownDecision, Path: path + "/id",
				Message: fmt.Sprintf("decision for evaluation %q, which the request does not carry (requested: %v)", d.ID, request.EvaluationIDs)})
		case answered[d.ID]:
			issues = append(issues, Issue{Code: CodeDuplicateDecision, Path: path + "/id",
				Message: fmt.Sprintf("evaluation %q is answered more than once; answer each requested id exactly once", d.ID)})
		}
		answered[d.ID] = true
		if d.Decision == DecisionMatch && d.Evidence == nil {
			issues = append(issues, Issue{Code: CodeMissingEvidence, Path: path,
				Message: fmt.Sprintf("evaluation %q is a match without evidence; a match carries evidence with an explanation, which the engine stores with the Match", d.ID)})
		}
	}
	for _, id := range request.EvaluationIDs {
		if !answered[id] {
			issues = append(issues, Issue{Code: CodeMissingDecision, Path: "/decisions",
				Message: fmt.Sprintf("evaluation %q is not answered; return exactly one decision per requested id", id)})
		}
	}
	return issues
}

func subscriptionPerfReferenceEvidenceIssues(doc any, request SubscriptionRequestView) []Issue {
	root, _ := doc.(map[string]any)
	decisions, _ := root["decisions"].([]any)
	known := map[string]bool{}
	for _, k := range request.PartKeys {
		known[k] = true
	}
	var issues []Issue
	for i, raw := range decisions {
		decision, _ := raw.(map[string]any)
		evidence, ok := decision["evidence"].(map[string]any)
		if !ok {
			continue
		}
		path := fmt.Sprintf("/decisions/%d/evidence", i)
		if explanation, ok := evidence["explanation"].(string); ok {
			if n := utf8.RuneCountInString(explanation); n > MaxExplanationRunes {
				issues = append(issues, Issue{Code: CodeEvidenceTooLarge, Path: path + "/explanation",
					Message: fmt.Sprintf("the explanation has %d code points; the engine stores at most %d", n, MaxExplanationRunes)})
			}
		}
		if keys, ok := evidence["part_keys"].([]any); ok {
			if len(keys) > MaxEvidencePartKeys {
				issues = append(issues, Issue{Code: CodeEvidenceTooLarge, Path: path + "/part_keys",
					Message: fmt.Sprintf("%d Part keys; the engine stores at most %d", len(keys), MaxEvidencePartKeys)})
			} else {
				for j, k := range keys {
					if key, ok := k.(string); ok && !known[key] {
						issues = append(issues, Issue{Code: CodeUnknownPartKey, Path: fmt.Sprintf("%s/part_keys/%d", path, j),
							Message: fmt.Sprintf("Part key %q is not a Part of the evaluated Record Version (Parts: %v)", key, request.PartKeys)})
					}
				}
			}
		}
		if details, ok := evidence["details"]; ok {
			if b, err := json.Marshal(details); err == nil && len(b) > MaxEvidenceDetailsBytes {
				issues = append(issues, Issue{Code: CodeDetailsTooLarge, Path: path + "/details",
					Message: fmt.Sprintf("details serialize to %d bytes of JSON; the engine stores at most %d", len(b), MaxEvidenceDetailsBytes)})
			}
		}
		if containsNUL(evidence) {
			issues = append(issues, Issue{Code: CodeInvalidEvidence, Path: path,
				Message: "the evidence contains a NUL character, which the engine cannot store"})
		}
	}
	return issues
}

// subscriptionPerfReferenceValidateObject is validateObject before the
// compiled schema cache.
func subscriptionPerfReferenceValidateObject(name, code string, value []byte, schemaRaw json.RawMessage) []Issue {
	path := "/" + name
	instance, err := decodeInstance(value)
	if err != nil {
		return []Issue{{Code: code, Path: path, Message: "not JSON: " + err.Error()}}
	}
	if _, ok := instance.(map[string]any); !ok {
		return []Issue{{Code: code, Path: path, Message: name + " must be a JSON object"}}
	}
	if len(schemaRaw) == 0 {
		return nil
	}
	schemaValue, err := decodeInstance(schemaRaw)
	var schema *jsonschema.Schema
	if err == nil {
		schema, err = compileUserSchema(schemaValue)
	}
	if err != nil {
		return []Issue{{Code: code, Path: path, Message: "the declared schema does not compile: " + err.Error()}}
	}
	err = schema.Validate(instance)
	var verr *jsonschema.ValidationError
	if errors.As(err, &verr) {
		return leafIssues(verr, code, path)
	}
	if err != nil {
		return []Issue{{Code: code, Path: path, Message: err.Error()}}
	}
	return nil
}

var subscriptionPerfRequest = SubscriptionRequestView{
	EvaluationIDs: []string{"e1", "e2", "e3"},
	PartKeys:      []string{"body", "title", "summary"},
}

func subscriptionPerfManyPartKeys(n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("p%d", i)
	}
	return keys
}

// subscriptionPerfDetails returns a details object whose compact encoding is
// exactly size bytes (size >= 10).
func subscriptionPerfDetails(size int) string {
	// {"k":"<fill>"} is 8 bytes of framing.
	return `{"k":"` + strings.Repeat("x", size-8) + `"}`
}

func subscriptionPerfDecisions(n int, evidence string) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf(`{"id":"e%d","decision":"match","evidence":%s}`, i, evidence)
	}
	return `{"decisions":[` + strings.Join(parts, ",") + `]}`
}

type subscriptionPerfCase struct {
	name    string
	raw     string
	request SubscriptionRequestView
	// fast reports that the single-pass scanner must accept the response.
	fast bool
}

func subscriptionPerfCases() []subscriptionPerfCase {
	req := subscriptionPerfRequest
	manyKeys := SubscriptionRequestView{EvaluationIDs: []string{"e1"}, PartKeys: subscriptionPerfManyPartKeys(120)}
	ev := func(s string) string {
		return `{"decisions":[{"id":"e1","decision":"match","evidence":` + s + `}]}`
	}
	quoted := func(keys []string) string {
		b, _ := json.Marshal(keys)
		return string(b)
	}
	wide := make([]string, 0, 300)
	for i := range 300 {
		wide = append(wide, fmt.Sprintf(`"k%d":%d`, i, i))
	}
	deep := strings.Repeat(`{"a":`, 300) + "1" + strings.Repeat("}", 300)
	ids := make([]string, 256)
	for i := range ids {
		ids[i] = fmt.Sprintf("e%d", i)
	}
	big := SubscriptionRequestView{EvaluationIDs: ids, PartKeys: req.PartKeys}
	return []subscriptionPerfCase{
		{"valid", `{"decisions":[{"id":"e1","decision":"match","evidence":{"explanation":"because","part_keys":["body"],"details":{"score":0.9}}},{"id":"e2","decision":"no_match"},{"id":"e3","decision":"not_ready"}]}`, req, true},
		{"valid whitespace", " \n\t{ \"decisions\" : [ { \"id\" : \"e1\" , \"decision\" : \"no_match\" } ] } \r\n", req, true},
		{"empty decisions", `{"decisions":[]}`, req, true},
		{"empty decisions no request", `{"decisions":[]}`, SubscriptionRequestView{}, true},
		{"escaped id", `{"decisions":[{"id":"\u0065\u0031","decision":"no_match"}]}`, req, true},
		{"escaped explanation", ev(`{"explanation":"line\nbreak \"quoted\" \u00e9"}`), req, true},
		{"escaped part key", ev(`{"explanation":"x","part_keys":["b\u006fdy"]}`), req, true},
		{"details html", ev(`{"explanation":"x","details":{"h":"<a href=\"x\">&amp;</a>","u":"\u2028\u2029","c":"\b\f\n\r\t\u0001\u001f","s":"\/","n":[-0,1.5e+3,-2E-2,true,false,null,{},[]]}}`), req, true},
		{"details lone surrogate", ev(`{"explanation":"x","details":{"s":"\ud800"}}`), req, true},
		{"details exact limit", ev(`{"explanation":"x","details":` + subscriptionPerfDetails(MaxEvidenceDetailsBytes) + `}`), req, true},
		{"details over limit", ev(`{"explanation":"x","details":` + subscriptionPerfDetails(MaxEvidenceDetailsBytes+1) + `}`), req, false},
		{"details html over limit", ev(`{"explanation":"x","details":{"k":"` + strings.Repeat("<", 2731) + `"}}`), req, false},
		{"details html under limit", ev(`{"explanation":"x","details":{"k":"` + strings.Repeat("<", 2729) + `"}}`), req, true},
		{"details pretty under limit raw over", ev(`{"explanation":"x","details":{"k":   "` + strings.Repeat("x", MaxEvidenceDetailsBytes-8) + `"   }}`), req, true},
		{"details wide object", ev(`{"explanation":"x","details":{` + strings.Join(wide, ",") + `}}`), req, true},
		{"details duplicate key", ev(`{"explanation":"x","details":{"a":"` + strings.Repeat("x", MaxEvidenceDetailsBytes) + `","a":1}}`), req, false},
		{"details duplicate key wide", ev(`{"explanation":"x","details":{` + strings.Join(wide, ",") + `,"k7":1}}`), req, false},
		{"details escaped key", ev(`{"explanation":"x","details":{"\u0061":1}}`), req, false},
		{"details deep", ev(`{"explanation":"x","details":` + deep + `}`), req, false},
		{"details not object", ev(`{"explanation":"x","details":[1]}`), req, false},
		{"details null", ev(`{"explanation":"x","details":null}`), req, false},
		{"details bad number", ev(`{"explanation":"x","details":{"n":01}}`), req, false},
		{"details bad number2", ev(`{"explanation":"x","details":{"n":1.}}`), req, false},
		{"details bad literal", ev(`{"explanation":"x","details":{"n":tru}}`), req, false},
		{"nul explanation", ev(`{"explanation":"a\u0000b"}`), req, false},
		{"nul part key", ev(`{"explanation":"x","part_keys":["\u0000"]}`), req, false},
		{"nul details value", ev(`{"explanation":"x","details":{"a":"\u0000"}}`), req, false},
		{"nul details key", ev(`{"explanation":"x","details":{"\u0000":1}}`), req, false},
		{"nul details nested", ev(`{"explanation":"x","details":{"a":[{"b":"x\u0000"}]}}`), req, false},
		{"raw nul", "{\"decisions\":[{\"id\":\"e1\",\"decision\":\"match\",\"evidence\":{\"explanation\":\"a\x00\"}}]}", req, false},
		{"nul id", `{"decisions":[{"id":"e\u0000","decision":"no_match"}]}`, req, false},
		{"explanation at limit", ev(`{"explanation":"` + strings.Repeat("é", MaxExplanationRunes) + `"}`), req, true},
		{"explanation over limit", ev(`{"explanation":"` + strings.Repeat("é", MaxExplanationRunes+1) + `"}`), req, false},
		{"explanation escaped over limit", ev(`{"explanation":"` + strings.Repeat(`\u00e9`, MaxExplanationRunes+1) + `"}`), req, false},
		{"explanation empty", ev(`{"explanation":""}`), req, false},
		{"explanation missing", ev(`{"part_keys":["body"]}`), req, false},
		{"explanation not string", ev(`{"explanation":1}`), req, false},
		{"evidence empty", ev(`{}`), req, false},
		{"evidence null", ev(`null`), req, false},
		{"evidence unknown field", ev(`{"explanation":"x","extra":1}`), req, false},
		{"evidence duplicate field", ev(`{"explanation":"x","explanation":"y"}`), req, false},
		{"part keys at limit", ev(`{"explanation":"x","part_keys":` + quoted(subscriptionPerfManyPartKeys(100)) + `}`), manyKeys, true},
		{"part keys over limit", ev(`{"explanation":"x","part_keys":` + quoted(subscriptionPerfManyPartKeys(101)) + `}`), manyKeys, false},
		{"part keys unknown", ev(`{"explanation":"x","part_keys":["body","nope","title","also"]}`), req, false},
		{"part keys unknown many", ev(`{"explanation":"x","part_keys":["p1","nope"]}`), manyKeys, false},
		{"part key empty", ev(`{"explanation":"x","part_keys":[""]}`), SubscriptionRequestView{EvaluationIDs: []string{"e1"}, PartKeys: []string{""}}, false},
		{"part key not string", ev(`{"explanation":"x","part_keys":[1]}`), req, false},
		{"part keys empty", ev(`{"explanation":"x","part_keys":[]}`), req, true},
		{"combined evidence issues", ev(`{"explanation":"` + strings.Repeat("a", MaxExplanationRunes+1) + `","part_keys":["zz"],"details":` + subscriptionPerfDetails(MaxEvidenceDetailsBytes+5) + `,"extra":"\u0000"}`), req, false},
		{"match without evidence", `{"decisions":[{"id":"e1","decision":"match"},{"id":"e2","decision":"no_match"}]}`, req, true},
		{"duplicate and unknown", `{"decisions":[{"id":"e1","decision":"no_match"},{"id":"e1","decision":"match"},{"id":"zz","decision":"not_ready"}]}`, req, true},
		{"unknown decision value", `{"decisions":[{"id":"e1","decision":"maybe"}]}`, req, false},
		{"escaped decision value", `{"decisions":[{"id":"e1","decision":"m\u0061tch","evidence":{"explanation":"x"}}]}`, req, false},
		{"decision missing", `{"decisions":[{"id":"e1"}]}`, req, false},
		{"id missing", `{"decisions":[{"decision":"no_match"}]}`, req, false},
		{"id empty", `{"decisions":[{"id":"","decision":"no_match"}]}`, req, false},
		{"id at limit", `{"decisions":[{"id":"` + strings.Repeat("é", 128) + `","decision":"no_match"}]}`, req, true},
		{"id over limit", `{"decisions":[{"id":"` + strings.Repeat("é", 129) + `","decision":"no_match"}]}`, req, false},
		{"id not string", `{"decisions":[{"id":1,"decision":"no_match"}]}`, req, false},
		{"duplicate id field", `{"decisions":[{"id":"e1","id":"e2","decision":"no_match"}]}`, req, false},
		{"case mismatched field", `{"decisions":[{"ID":"e1","decision":"no_match"}]}`, req, false},
		{"case mismatched root", `{"Decisions":[]}`, req, false},
		{"escaped root key", `{"d\u0065cisions":[]}`, req, false},
		{"unknown decision field", `{"decisions":[{"id":"e1","decision":"no_match","x":1}]}`, req, false},
		{"unknown root field", `{"decisions":[],"x":1}`, req, false},
		{"duplicate root field", `{"decisions":[{"id":"zz","decision":"no_match"}],"decisions":[]}`, req, false},
		{"decision not object", `{"decisions":[1]}`, req, false},
		{"decisions not array", `{"decisions":{}}`, req, false},
		{"decisions missing", `{}`, req, false},
		{"root array", `[]`, req, false},
		{"decisions at limit", subscriptionPerfDecisions(256, `{"explanation":"x"}`), big, true},
		{"decisions over limit", subscriptionPerfDecisions(257, `{"explanation":"x"}`), big, false},
		{"trailing garbage", `{"decisions":[]} x`, req, false},
		{"trailing value", `{"decisions":[]}{}`, req, false},
		{"trailing comma", `{"decisions":[{"id":"e1","decision":"no_match"},]}`, req, false},
		{"truncated", `{"decisions":[{"id":"e1","decision":"no_ma`, req, false},
		{"not json", `nope`, req, false},
		{"empty", ``, req, false},
		{"invalid utf8 id", "{\"decisions\":[{\"id\":\"e\xff\",\"decision\":\"no_match\"}]}", req, false},
		{"invalid utf8 details", "{\"decisions\":[{\"id\":\"e1\",\"decision\":\"match\",\"evidence\":{\"explanation\":\"x\",\"details\":{\"a\":\"\xc3\"}}}]}", req, false},
		{"bad escape", `{"decisions":[{"id":"e\x","decision":"no_match"}]}`, req, false},
		{"bom", "\ufeff{\"decisions\":[]}", req, false},
	}
}

// subscriptionPerfNormalize sorts the property lists of schema messages: the
// validator lists them in map order, so even the reference is not stable.
func subscriptionPerfNormalize(issues []Issue) []Issue {
	out := append([]Issue(nil), issues...)
	for i, issue := range out {
		for _, prefix := range []string{"additional properties ", "missing properties "} {
			list, ok := strings.CutPrefix(issue.Message, prefix)
			if !ok {
				continue
			}
			list, notAllowed := strings.CutSuffix(list, " not allowed")
			names := strings.Split(list, ", ")
			slices.Sort(names)
			out[i].Message = prefix + strings.Join(names, ", ")
			if notAllowed {
				out[i].Message += " not allowed"
			}
		}
	}
	// Sibling schema violations come in map order too: sort each run of
	// them, keeping the precedence of semantic issues over schema ones.
	for start := 0; start < len(out); {
		end := start
		for end < len(out) && out[end].Code == CodeSchema {
			end++
		}
		slices.SortStableFunc(out[start:end], func(a, b Issue) int {
			return strings.Compare(a.Path+"\x00"+a.Message, b.Path+"\x00"+b.Message)
		})
		start = max(end, start+1)
	}
	return out
}

func subscriptionPerfSameIssues(got, want []Issue) bool {
	return reflect.DeepEqual(subscriptionPerfNormalize(got), subscriptionPerfNormalize(want))
}

func TestSubscriptionPerfParity(t *testing.T) {
	for _, c := range subscriptionPerfCases() {
		t.Run(c.name, func(t *testing.T) {
			got := CheckSubscriptionOutput([]byte(c.raw), c.request, nil)
			want := subscriptionPerfReferenceCheck([]byte(c.raw), c.request, nil)
			if !subscriptionPerfSameIssues(got, want) {
				t.Fatalf("issues differ\n got: %#v\nwant: %#v", got, want)
			}
			scan := subscriptionScanner{b: []byte(c.raw), partKeys: c.request.PartKeys}
			if _, fast := scan.response(); fast != c.fast {
				t.Fatalf("fast path accepted = %v, want %v (reference issues: %v)", fast, c.fast, want)
			}
		})
	}
}

func TestSubscriptionPerfFastPathImpliesNoGenericIssues(t *testing.T) {
	for _, c := range subscriptionPerfCases() {
		scan := subscriptionScanner{b: []byte(c.raw), partKeys: c.request.PartKeys}
		fast, ok := scan.response()
		if !ok {
			continue
		}
		generic, issues := checkSubscriptionOutputGeneric([]byte(c.raw), c.request)
		if len(issues) > 0 {
			t.Errorf("%s: fast path accepted a response with generic issues %v", c.name, issues)
			continue
		}
		if !reflect.DeepEqual(fast, generic) {
			t.Errorf("%s: decisions differ\n fast: %#v\n generic: %#v", c.name, fast, generic)
		}
	}
}

func TestSubscriptionPerfResponseTooLarge(t *testing.T) {
	m := &Manifest{Contributions: Contributions{Subscription: &Subscription{Limits: SubscriptionLimits{MaxResponseBytes: 16}}}}
	raw := []byte(`{"decisions":[{"id":"e1","decision":"no_match"}]}`)
	got := CheckSubscriptionOutput(raw, subscriptionPerfRequest, m)
	want := subscriptionPerfReferenceCheck(raw, subscriptionPerfRequest, m)
	if !reflect.DeepEqual(got, want) || len(got) != 1 || got[0].Code != CodeResponseTooLarge {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// TestSubscriptionPerfRandomParity mutates valid responses byte by byte and
// checks the optimized and reference checks always agree.
func TestSubscriptionPerfRandomParity(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	alphabet := []byte(`{}[]",:\ u0123456789abcdefnrtlsx-+.eE<>&` + "\x00\x01\n\xff\xc3")
	var seeds [][]byte
	for _, c := range subscriptionPerfCases() {
		if len(c.raw) < 4096 {
			seeds = append(seeds, []byte(c.raw))
		}
	}
	iterations := 20000
	if testing.Short() {
		iterations = 2000
	}
	for range iterations {
		raw := append([]byte(nil), seeds[r.IntN(len(seeds))]...)
		for range 1 + r.IntN(3) {
			if len(raw) == 0 {
				break
			}
			i := r.IntN(len(raw))
			switch r.IntN(3) {
			case 0:
				raw[i] = alphabet[r.IntN(len(alphabet))]
			case 1:
				raw = append(raw[:i], raw[i+1:]...)
			default:
				raw = append(raw[:i], append([]byte{alphabet[r.IntN(len(alphabet))]}, raw[i:]...)...)
			}
		}
		got := CheckSubscriptionOutput(raw, subscriptionPerfRequest, nil)
		want := subscriptionPerfReferenceCheck(raw, subscriptionPerfRequest, nil)
		if !subscriptionPerfSameIssues(got, want) {
			t.Fatalf("issues differ for %q\n got: %#v\nwant: %#v", raw, got, want)
		}
	}
}

func FuzzSubscriptionPerfParity(f *testing.F) {
	for _, c := range subscriptionPerfCases() {
		f.Add([]byte(c.raw))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		got := CheckSubscriptionOutput(raw, subscriptionPerfRequest, nil)
		want := subscriptionPerfReferenceCheck(raw, subscriptionPerfRequest, nil)
		if !subscriptionPerfSameIssues(got, want) {
			t.Fatalf("issues differ for %q\n got: %#v\nwant: %#v", raw, got, want)
		}
	})
}

// TestSubscriptionPerfCompactSize checks the details size against
// json.Marshal for every ASCII byte, the escaped runes and invalid UTF-8.
func TestSubscriptionPerfCompactSize(t *testing.T) {
	var values []any
	for c := range 128 {
		values = append(values, string(rune(c)), "a"+string(rune(c))+"b")
	}
	values = append(values,
		"\u2028", "\u2029", "\ufffd", "é", "日本", "😀", "\xff", "a\xc3", "\xed\xa0\x80",
		nil, true, false, json.Number("0"), json.Number("-1.5e+10"), json.Number(""),
		map[string]any{}, []any{}, map[string]any{"<": []any{"&", json.Number("1"), nil}, "b\u2028": map[string]any{"c": false}},
		[]any{map[string]any{"a": "b"}, []any{}, "x"},
		3.25, 7,
	)
	for _, v := range values {
		want, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := subscriptionCompactSize(v)
		if !ok || got != len(want) {
			t.Errorf("size of %#v = %d, %v; json.Marshal gives %d (%s)", v, got, ok, len(want), want)
		}
		if s, isString := v.(string); isString {
			if n := subscriptionBytesSize([]byte(s)); n != len(want) {
				t.Errorf("raw size of %q = %d; json.Marshal gives %d", s, n, len(want))
			}
		}
	}
	if _, ok := subscriptionCompactSize(json.Number("1x")); ok {
		t.Error("an invalid json.Number must not be sized: json.Marshal fails")
	}
}

func TestSubscriptionPerfValidateObjectParity(t *testing.T) {
	schemas := []string{
		``,
		`{"type":"object","required":["q"],"properties":{"q":{"type":"string","minLength":2}},"additionalProperties":false}`,
		`{"type":"object","properties":{"n":{"type":"integer","maximum":3}}}`,
		`{"type":"nope"}`,
		`{"$ref":"https://example.com/x.json"}`,
		`not json`,
	}
	values := []string{`{}`, `{"q":"ab"}`, `{"q":"a","x":1}`, `{"n":4}`, `[]`, `nope`, `{"q":1}`}
	for range 2 { // the second round reads the cache
		for _, schema := range schemas {
			for _, value := range values {
				got := validateObject("expression", CodeInvalidExpression, []byte(value), json.RawMessage(schema))
				want := subscriptionPerfReferenceValidateObject("expression", CodeInvalidExpression, []byte(value), json.RawMessage(schema))
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("schema %s value %s\n got: %#v\nwant: %#v", schema, value, got, want)
				}
			}
		}
	}
}

func TestSubscriptionPerfValidateObjectConcurrent(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","required":["q"]}`)
	want := subscriptionPerfReferenceValidateObject("configuration", CodeInvalidSubscriptionConfiguration, []byte(`{}`), schema)
	done := make(chan []Issue)
	for range 8 {
		go func() {
			var last []Issue
			for range 50 {
				last = validateObject("configuration", CodeInvalidSubscriptionConfiguration, []byte(`{}`), schema)
			}
			done <- last
		}()
	}
	for range 8 {
		if got := <-done; !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

type subscriptionPerfBench struct {
	name    string
	raw     []byte
	request SubscriptionRequestView
}

func subscriptionPerfBenches() []subscriptionPerfBench {
	ids := make([]string, 256)
	for i := range ids {
		ids[i] = fmt.Sprintf("e%d", i)
	}
	parts := subscriptionPerfManyPartKeys(40)
	detail := map[string]any{"score": 0.93, "terms": []string{"alpha", "beta", "gamma"}, "spans": []map[string]int{{"start": 1, "end": 9}, {"start": 30, "end": 41}}}
	db, _ := json.Marshal(detail)
	evidence := fmt.Sprintf(`{"explanation":"%s","part_keys":["p1","p7","p30"],"details":%s}`, strings.Repeat("matched term alpha near beta. ", 8), db)
	small := `{"decisions":[{"id":"e0","decision":"match","evidence":` + evidence + `},{"id":"e1","decision":"no_match"},{"id":"e2","decision":"not_ready"}]}`
	large := subscriptionPerfDecisions(256, evidence)
	invalid := `{"decisions":[{"id":"e0","decision":"match","evidence":{"explanation":"x","part_keys":["nope"]}}]}`
	return []subscriptionPerfBench{
		{"small", []byte(small), SubscriptionRequestView{EvaluationIDs: ids[:3], PartKeys: parts}},
		{"large", []byte(large), SubscriptionRequestView{EvaluationIDs: ids, PartKeys: parts}},
		{"details16k", []byte(`{"decisions":[{"id":"e0","decision":"match","evidence":{"explanation":"x","details":` + subscriptionPerfDetails(MaxEvidenceDetailsBytes) + `}}]}`), SubscriptionRequestView{EvaluationIDs: ids[:1], PartKeys: parts}},
		{"invalid", []byte(invalid), SubscriptionRequestView{EvaluationIDs: ids[:1], PartKeys: parts}},
	}
}

func BenchmarkSubscriptionPerfCheckOutput(b *testing.B) {
	for _, bench := range subscriptionPerfBenches() {
		if got, want := CheckSubscriptionOutput(bench.raw, bench.request, nil), subscriptionPerfReferenceCheck(bench.raw, bench.request, nil); !reflect.DeepEqual(got, want) {
			b.Fatalf("%s: parity broken: %v vs %v", bench.name, got, want)
		}
		b.Run(bench.name+"/reference", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(bench.raw)))
			for b.Loop() {
				subscriptionPerfReferenceCheck(bench.raw, bench.request, nil)
			}
		})
		b.Run(bench.name+"/optimized", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(bench.raw)))
			for b.Loop() {
				CheckSubscriptionOutput(bench.raw, bench.request, nil)
			}
		})
	}
}

func BenchmarkSubscriptionPerfValidateObject(b *testing.B) {
	schema := json.RawMessage(`{"type":"object","required":["q"],"properties":{"q":{"type":"string","minLength":1,"maxLength":512},"limit":{"type":"integer","minimum":1,"maximum":100}},"additionalProperties":false}`)
	value := []byte(`{"q":"alpha beta","limit":10}`)
	b.Run("reference", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			subscriptionPerfReferenceValidateObject("expression", CodeInvalidExpression, value, schema)
		}
	})
	b.Run("optimized", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			validateObject("expression", CodeInvalidExpression, value, schema)
		}
	})
}
