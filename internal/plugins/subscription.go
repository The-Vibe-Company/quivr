package plugins

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Evidence bounds of a subscription decision. They mirror the bounds the
// monitoring engine applies to Match evidence (internal/monitoring), so a
// certified plugin never produces evidence the engine refuses.
const (
	MaxExplanationRunes     = 4096
	MaxEvidencePartKeys     = 100
	MaxEvidenceDetailsBytes = 16 << 10
)

// Subscription decisions.
const (
	DecisionMatch    = "match"
	DecisionNoMatch  = "no_match"
	DecisionNotReady = "not_ready"
)

// Issue codes for subscription requests and output.
const (
	CodeMissingDecision                  = "missing_decision"
	CodeDuplicateDecision                = "duplicate_decision"
	CodeUnknownDecision                  = "unknown_decision"
	CodeMissingEvidence                  = "missing_evidence"
	CodeUnknownPartKey                   = "unknown_part_key"
	CodeEvidenceTooLarge                 = "evidence_too_large"
	CodeDetailsTooLarge                  = "details_too_large"
	CodeInvalidEvidence                  = "invalid_evidence"
	CodeInvalidExpression                = "invalid_expression"
	CodeInvalidSubscriptionConfiguration = "invalid_subscription_configuration"
)

// SubscriptionMaxResponseBytes is the response bound for a subscription
// Contribution: the declared max_response_bytes (or its default), capped by
// EngineMaxResponseBytes.
func SubscriptionMaxResponseBytes(m *Manifest) int {
	limit := DefaultMaxResponseBytes
	if m != nil && m.Contributions.Subscription != nil && m.Contributions.Subscription.Limits.MaxResponseBytes > 0 {
		limit = m.Contributions.Subscription.Limits.MaxResponseBytes
	}
	return min(limit, EngineMaxResponseBytes)
}

// SubscriptionRequestView is what output validation needs from a subscription
// request: the evaluation ids and the Part keys of the evaluated Version.
type SubscriptionRequestView struct {
	EvaluationIDs []string
	PartKeys      []string
}

// ViewSubscriptionRequest reads a subscription request body.
func ViewSubscriptionRequest(request []byte) (SubscriptionRequestView, error) {
	var r struct {
		Record struct {
			Parts []struct {
				Key string `json:"key"`
			} `json:"parts"`
		} `json:"record"`
		Evaluations []struct {
			ID string `json:"id"`
		} `json:"evaluations"`
	}
	if err := json.Unmarshal(request, &r); err != nil {
		return SubscriptionRequestView{}, err
	}
	var view SubscriptionRequestView
	for _, p := range r.Record.Parts {
		view.PartKeys = append(view.PartKeys, p.Key)
	}
	for _, e := range r.Evaluations {
		view.EvaluationIDs = append(view.EvaluationIDs, e.ID)
	}
	return view, nil
}

// SubscriptionDecision is one decoded decision of a valid response.
type SubscriptionDecision struct {
	ID       string                `json:"id"`
	Decision string                `json:"decision"`
	Evidence *SubscriptionEvidence `json:"evidence,omitempty"`
}

// SubscriptionEvidence is the bounded evidence of a decision.
type SubscriptionEvidence struct {
	Explanation string         `json:"explanation"`
	PartKeys    []string       `json:"part_keys,omitempty"`
	Details     map[string]any `json:"details,omitempty"`
}

// CheckSubscriptionOutput judges a 200 subscription response exactly as the
// engine does before it records any decision: the response bound, the
// evidence bounds (explanation at most 4096 runes, at most 100 Part keys that
// exist in the request, details at most 16 KiB of JSON, no NUL character),
// the response schema (unknown fields are rejected), then exactly one
// decision per requested evaluation, with evidence for every match.
//
// A conforming response is judged in a single strict pass over the raw
// bytes. Anything that pass does not positively accept (an evidence or schema
// violation, an escaped object key, a duplicate key, invalid UTF-8, ...) is
// judged again by the generic decoder and the response schema, so the
// reported issues never depend on which path ran.
func CheckSubscriptionOutput(raw []byte, request SubscriptionRequestView, m *Manifest) []Issue {
	if limit := SubscriptionMaxResponseBytes(m); len(raw) > limit {
		return []Issue{{Code: CodeResponseTooLarge, Message: fmt.Sprintf("the response is %d bytes; the limit is %d (declared max_response_bytes, capped by the engine at %d)", len(raw), limit, EngineMaxResponseBytes)}}
	}
	scan := subscriptionScanner{b: raw, partKeys: request.PartKeys}
	decisions, ok := scan.response()
	if !ok {
		var issues []Issue
		decisions, issues = checkSubscriptionOutputGeneric(raw, request)
		if len(issues) > 0 {
			return issues
		}
	}
	return subscriptionDecisionIssues(decisions, request)
}

// subscriptionDecisionView is what the decision checks read of a decision.
type subscriptionDecisionView struct {
	id, decision string
	evidence     bool
}

// checkSubscriptionOutputGeneric is the reference path: the generic decoder,
// the evidence bounds and the response schema.
func checkSubscriptionOutputGeneric(raw []byte, request SubscriptionRequestView) ([]subscriptionDecisionView, []Issue) {
	instance, err := decodeInstance(raw)
	if err != nil {
		return nil, []Issue{{Code: CodeSchema, Message: "not JSON: " + err.Error()}}
	}
	semantic := evidenceIssues(instance, request)
	schemaIssues, err := validateAgainst("subscription-response.schema.json", instance)
	if err != nil {
		return nil, []Issue{{Code: CodeSchema, Message: err.Error()}}
	}
	issues := append(semantic, withoutCovered(schemaIssues, semantic)...)
	if len(issues) > 0 {
		return nil, issues
	}
	var response struct {
		Decisions []SubscriptionDecision `json:"decisions"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, []Issue{{Code: CodeSchema, Path: "/decisions", Message: err.Error()}}
	}
	decisions := make([]subscriptionDecisionView, len(response.Decisions))
	for i, d := range response.Decisions {
		decisions[i] = subscriptionDecisionView{id: d.ID, decision: d.Decision, evidence: d.Evidence != nil}
	}
	return decisions, nil
}

// subscriptionDecisionIssues checks exactly one decision per requested
// evaluation, with evidence for every match.
func subscriptionDecisionIssues(decisions []subscriptionDecisionView, request SubscriptionRequestView) []Issue {
	var issues []Issue
	requested := make(map[string]bool, len(request.EvaluationIDs))
	for _, id := range request.EvaluationIDs {
		requested[id] = true
	}
	answered := make(map[string]bool, len(decisions))
	for i, d := range decisions {
		switch {
		case !requested[d.id]:
			issues = append(issues, Issue{Code: CodeUnknownDecision, Path: subscriptionDecisionPath(i) + "/id",
				Message: fmt.Sprintf("decision for evaluation %q, which the request does not carry (requested: %v)", d.id, request.EvaluationIDs)})
		case answered[d.id]:
			issues = append(issues, Issue{Code: CodeDuplicateDecision, Path: subscriptionDecisionPath(i) + "/id",
				Message: fmt.Sprintf("evaluation %q is answered more than once; answer each requested id exactly once", d.id)})
		}
		answered[d.id] = true
		if d.decision == DecisionMatch && !d.evidence {
			issues = append(issues, Issue{Code: CodeMissingEvidence, Path: subscriptionDecisionPath(i),
				Message: fmt.Sprintf("evaluation %q is a match without evidence; a match carries evidence with an explanation, which the engine stores with the Match", d.id)})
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

func subscriptionDecisionPath(i int) string {
	return "/decisions/" + strconv.Itoa(i)
}

// evidenceIssues applies the evidence bounds JSON Schema cannot express, or
// expresses without a specific code. It reads the generic document
// defensively because it runs before, and independently of, the schema.
func evidenceIssues(doc any, request SubscriptionRequestView) []Issue {
	root, _ := doc.(map[string]any)
	decisions, _ := root["decisions"].([]any)
	var known map[string]bool
	var issues []Issue
	for i, raw := range decisions {
		decision, _ := raw.(map[string]any)
		evidence, ok := decision["evidence"].(map[string]any)
		if !ok {
			continue
		}
		path := ""
		evidencePath := func() string {
			if path == "" {
				path = subscriptionDecisionPath(i) + "/evidence"
			}
			return path
		}
		if explanation, ok := evidence["explanation"].(string); ok {
			if n := utf8.RuneCountInString(explanation); n > MaxExplanationRunes {
				issues = append(issues, Issue{Code: CodeEvidenceTooLarge, Path: evidencePath() + "/explanation",
					Message: fmt.Sprintf("the explanation has %d code points; the engine stores at most %d", n, MaxExplanationRunes)})
			}
		}
		if keys, ok := evidence["part_keys"].([]any); ok {
			if len(keys) > MaxEvidencePartKeys {
				issues = append(issues, Issue{Code: CodeEvidenceTooLarge, Path: evidencePath() + "/part_keys",
					Message: fmt.Sprintf("%d Part keys; the engine stores at most %d", len(keys), MaxEvidencePartKeys)})
			} else {
				for j, k := range keys {
					key, ok := k.(string)
					if !ok {
						continue
					}
					if known == nil {
						known = make(map[string]bool, len(request.PartKeys))
						for _, k := range request.PartKeys {
							known[k] = true
						}
					}
					if !known[key] {
						issues = append(issues, Issue{Code: CodeUnknownPartKey, Path: evidencePath() + "/part_keys/" + strconv.Itoa(j),
							Message: fmt.Sprintf("Part key %q is not a Part of the evaluated Record Version (Parts: %v)", key, request.PartKeys)})
					}
				}
			}
		}
		if details, ok := evidence["details"]; ok {
			if n, ok := subscriptionCompactSize(details); ok && n > MaxEvidenceDetailsBytes {
				issues = append(issues, Issue{Code: CodeDetailsTooLarge, Path: evidencePath() + "/details",
					Message: fmt.Sprintf("details serialize to %d bytes of JSON; the engine stores at most %d", n, MaxEvidenceDetailsBytes)})
			}
		}
		// The engine stores evidence as JSON text, which cannot hold NUL.
		if containsNUL(evidence) {
			issues = append(issues, Issue{Code: CodeInvalidEvidence, Path: evidencePath(),
				Message: "the evidence contains a NUL character, which the engine cannot store"})
		}
	}
	return issues
}

// subscriptionCompactSize returns len(json.Marshal(v)) for a value of the
// generic decoder without building the encoding. ok is false when
// json.Marshal would fail.
func subscriptionCompactSize(v any) (int, bool) {
	switch v := v.(type) {
	case nil:
		return len("null"), true
	case bool:
		if v {
			return len("true"), true
		}
		return len("false"), true
	case string:
		return subscriptionStringSize(v), true
	case json.Number:
		if v == "" {
			return len("0"), true
		}
		if !json.Valid([]byte(v)) {
			return 0, false
		}
		return len(v), true
	case map[string]any:
		n := 2 + max(len(v)-1, 0) + len(v) // braces, commas, colons
		for k, e := range v {
			size, ok := subscriptionCompactSize(e)
			if !ok {
				return 0, false
			}
			n += subscriptionStringSize(k) + size
		}
		return n, true
	case []any:
		n := 2 + max(len(v)-1, 0)
		for _, e := range v {
			size, ok := subscriptionCompactSize(e)
			if !ok {
				return 0, false
			}
			n += size
		}
		return n, true
	}
	b, err := json.Marshal(v)
	if err != nil {
		return 0, false
	}
	return len(b), true
}

// subscriptionStringSize returns the length json.Marshal gives a string,
// quotes included: HTML-safe escaping, short escapes for the usual control
// characters, U+FFFD for invalid UTF-8, and escaped U+2028 and U+2029.
func subscriptionStringSize(s string) int {
	n := 2
	for i := 0; i < len(s); {
		if c := s[i]; c < utf8.RuneSelf {
			n += subscriptionASCIISize(c)
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		n += subscriptionRuneSize(r, size)
		i += size
	}
	return n
}

// subscriptionBytesSize is subscriptionStringSize for raw string content.
func subscriptionBytesSize(b []byte) int {
	n := 2
	for i := 0; i < len(b); {
		if c := b[i]; c < utf8.RuneSelf {
			n += subscriptionASCIISize(c)
			i++
			continue
		}
		r, size := utf8.DecodeRune(b[i:])
		n += subscriptionRuneSize(r, size)
		i += size
	}
	return n
}

func subscriptionASCIISize(c byte) int {
	switch c {
	case '"', '\\', '\b', '\f', '\n', '\r', '\t':
		return 2
	case '<', '>', '&':
		return 6
	}
	if c < 0x20 {
		return 6
	}
	return 1
}

func subscriptionRuneSize(r rune, size int) int {
	switch {
	case r == utf8.RuneError && size == 1:
		return len("\ufffd") // invalid UTF-8 is written as U+FFFD
	case r == '\u2028' || r == '\u2029':
		return len(`\u2028`)
	}
	return size
}

// ValidateSubscriptionItem validates a Saved Query expression and a
// Subscription evaluator configuration (JSON objects) against the schemas the
// manifest's subscription Contribution declares, as the core does when it
// pins them. Issue paths start with /expression or /configuration.
func ValidateSubscriptionItem(m *Manifest, expression, configuration []byte) []Issue {
	var sub *Subscription
	if m != nil {
		sub = m.Contributions.Subscription
	}
	if sub == nil {
		return []Issue{{Code: CodeInvalidManifest, Path: "/contributions/subscription", Message: "the manifest declares no subscription Contribution"}}
	}
	var issues []Issue
	for _, target := range []struct {
		name, code string
		value      []byte
		schema     json.RawMessage
	}{
		{"expression", CodeInvalidExpression, expression, sub.ExpressionSchema},
		{"configuration", CodeInvalidSubscriptionConfiguration, configuration, sub.ConfigurationSchema},
	} {
		issues = append(issues, validateObject(target.name, target.code, target.value, target.schema)...)
	}
	return issues
}

func SubscriptionQueryVectorApplies(m *Manifest, expression []byte) bool {
	sub := m.Contributions.Subscription
	return sub.Vectors != nil && sub.Vectors.Query &&
		len(validateObject("expression", CodeInvalidExpression, expression, sub.ExpressionSchema)) == 0 &&
		len(validateObject("expression", CodeInvalidExpression, expression, sub.Vectors.QueryExpressionSchema)) == 0
}

func validateObject(name, code string, value []byte, schemaRaw json.RawMessage) []Issue {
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
	// Compiled schemas (and compile errors) are cached by the SHA-256 of the
	// raw schema in the same bounded cache as configuration schemas: both are
	// plugin-declared JSON Schema documents compiled the same way.
	schema, err := compiledConfigSchemaFor(schemaRaw)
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

// SubscriptionMaxRequestBytes bounds a subscription request: the core never
// sends a larger one and splits a batch that would exceed it.
const SubscriptionMaxRequestBytes = 16 << 20

// Bounds of the strict single-pass subscription response scanner. Exceeding
// one only sends the response to the generic path.
const (
	subscriptionScanMaxDepth  = 256
	subscriptionScanMaxLinear = 16 // keys looked up without a map
	subscriptionMaxDecisions  = 256
	subscriptionMaxIDRunes    = 128
)

// Keys seen in one decision object.
const (
	subscriptionDecisionKeyID = 1 << iota
	subscriptionDecisionKeyDec
	subscriptionDecisionKeyEv
)

// subscriptionScanner reads a subscription response in one strict pass. It
// accepts only a response that the generic decoder, the evidence bounds and
// the response schema would all accept with no issue; every method returns
// false on anything else, and the caller then judges the response on the
// generic path. False is therefore always safe; true must never be wrong.
type subscriptionScanner struct {
	b        []byte
	i        int
	partKeys []string
	known    map[string]struct{}
	keys     [][]byte // stack of the keys of the open details objects
}

func (s *subscriptionScanner) response() ([]subscriptionDecisionView, bool) {
	if !s.consume('{') {
		return nil, false
	}
	key, escaped, ok := s.str()
	if !ok || escaped || string(key) != "decisions" || !s.consume(':') || !s.consume('[') {
		return nil, false
	}
	var decisions []subscriptionDecisionView
	if !s.consume(']') {
		for {
			if len(decisions) == subscriptionMaxDecisions {
				return nil, false
			}
			d, ok := s.decision()
			if !ok {
				return nil, false
			}
			decisions = append(decisions, d)
			if s.consume(']') {
				break
			}
			if !s.consume(',') {
				return nil, false
			}
		}
	}
	if !s.consume('}') {
		return nil, false
	}
	s.ws()
	if s.i != len(s.b) {
		return nil, false
	}
	if decisions == nil {
		decisions = []subscriptionDecisionView{}
	}
	return decisions, true
}

func (s *subscriptionScanner) decision() (subscriptionDecisionView, bool) {
	var d subscriptionDecisionView
	if !s.consume('{') || s.consume('}') {
		return d, false
	}
	seen := 0
	for {
		key, escaped, ok := s.str()
		if !ok || escaped || !s.consume(':') {
			return d, false
		}
		var bit int
		switch string(key) {
		case "id":
			bit = subscriptionDecisionKeyID
			id, ok := s.text()
			if !ok {
				return d, false
			}
			if n := utf8.RuneCountInString(id); n < 1 || n > subscriptionMaxIDRunes {
				return d, false
			}
			d.id = id
		case "decision":
			bit = subscriptionDecisionKeyDec
			content, escaped, ok := s.str()
			if !ok || escaped {
				return d, false
			}
			switch string(content) {
			case DecisionMatch:
				d.decision = DecisionMatch
			case DecisionNoMatch:
				d.decision = DecisionNoMatch
			case DecisionNotReady:
				d.decision = DecisionNotReady
			default:
				return d, false
			}
		case "evidence":
			bit = subscriptionDecisionKeyEv
			if !s.evidence() {
				return d, false
			}
			d.evidence = true
		default:
			return d, false
		}
		if seen&bit != 0 {
			return d, false
		}
		seen |= bit
		if s.consume('}') {
			break
		}
		if !s.consume(',') {
			return d, false
		}
	}
	const required = subscriptionDecisionKeyID | subscriptionDecisionKeyDec
	return d, seen&required == required
}

func (s *subscriptionScanner) evidence() bool {
	if !s.consume('{') || s.consume('}') {
		return false
	}
	var explanation, partKeys, details bool
	for {
		key, escaped, ok := s.str()
		if !ok || escaped || !s.consume(':') {
			return false
		}
		switch string(key) {
		case "explanation":
			if explanation {
				return false
			}
			explanation = true
			content, escaped, ok := s.str()
			if !ok {
				return false
			}
			n := utf8.RuneCount(content)
			if escaped {
				text, ok := s.unescape(content)
				if !ok {
					return false
				}
				n = utf8.RuneCountInString(text)
			}
			if n < 1 || n > MaxExplanationRunes {
				return false
			}
		case "part_keys":
			if partKeys || !s.partKeyList() {
				return false
			}
			partKeys = true
		case "details":
			if details || !s.peek('{') {
				return false
			}
			details = true
			size, ok := s.value(0)
			if !ok || size > MaxEvidenceDetailsBytes {
				return false
			}
		default:
			return false
		}
		if s.consume('}') {
			break
		}
		if !s.consume(',') {
			return false
		}
	}
	return explanation
}

func (s *subscriptionScanner) partKeyList() bool {
	if !s.consume('[') {
		return false
	}
	if s.consume(']') {
		return true
	}
	for n := 1; ; n++ {
		if n > MaxEvidencePartKeys {
			return false
		}
		content, escaped, ok := s.str()
		if !ok {
			return false
		}
		if escaped {
			text, ok := s.unescape(content)
			if !ok || !s.knownPartKey(text) {
				return false
			}
		} else if len(content) == 0 || !s.knownPartKey(string(content)) {
			return false
		}
		if s.consume(']') {
			return true
		}
		if !s.consume(',') {
			return false
		}
	}
}

func (s *subscriptionScanner) knownPartKey(key string) bool {
	if key == "" {
		return false
	}
	if len(s.partKeys) <= subscriptionScanMaxLinear {
		for _, k := range s.partKeys {
			if k == key {
				return true
			}
		}
		return false
	}
	if s.known == nil {
		s.known = make(map[string]struct{}, len(s.partKeys))
		for _, k := range s.partKeys {
			s.known[k] = struct{}{}
		}
	}
	_, ok := s.known[key]
	return ok
}

// value scans one JSON value of details and returns the length of its
// compact json.Marshal encoding.
func (s *subscriptionScanner) value(depth int) (int, bool) {
	if depth > subscriptionScanMaxDepth {
		return 0, false
	}
	s.ws()
	if s.i >= len(s.b) {
		return 0, false
	}
	switch c := s.b[s.i]; {
	case c == '{':
		return s.object(depth)
	case c == '[':
		s.i++
		n := 2
		if s.consume(']') {
			return n, true
		}
		for {
			size, ok := s.value(depth + 1)
			if !ok {
				return 0, false
			}
			n += size
			if n > MaxEvidenceDetailsBytes {
				return 0, false
			}
			if s.consume(']') {
				return n, true
			}
			if !s.consume(',') {
				return 0, false
			}
			n++
		}
	case c == '"':
		content, escaped, ok := s.str()
		if !ok {
			return 0, false
		}
		if escaped {
			text, ok := s.unescape(content)
			if !ok {
				return 0, false
			}
			return subscriptionStringSize(text), true
		}
		return subscriptionBytesSize(content), true
	case c == '-' || ('0' <= c && c <= '9'):
		return s.number()
	case c == 't':
		return s.literal("true")
	case c == 'f':
		return s.literal("false")
	case c == 'n':
		return s.literal("null")
	}
	return 0, false
}

func (s *subscriptionScanner) object(depth int) (int, bool) {
	s.i++ // '{'
	n := 2
	if s.consume('}') {
		return n, true
	}
	base := len(s.keys)
	defer func() { s.keys = s.keys[:base] }()
	var set map[string]struct{}
	for {
		key, escaped, ok := s.str()
		if !ok || escaped || !s.consume(':') {
			return 0, false
		}
		// The generic decoder keeps the last of duplicate keys, which changes
		// the serialized size: leave duplicates to the generic path.
		if set != nil {
			if _, dup := set[string(key)]; dup {
				return 0, false
			}
			set[string(key)] = struct{}{}
		} else {
			for _, k := range s.keys[base:] {
				if string(k) == string(key) {
					return 0, false
				}
			}
			s.keys = append(s.keys, key)
			if len(s.keys)-base > subscriptionScanMaxLinear {
				set = make(map[string]struct{}, 2*subscriptionScanMaxLinear)
				for _, k := range s.keys[base:] {
					set[string(k)] = struct{}{}
				}
			}
		}
		size, ok := s.value(depth + 1)
		if !ok {
			return 0, false
		}
		n += subscriptionBytesSize(key) + 1 + size
		if n > MaxEvidenceDetailsBytes {
			return 0, false
		}
		if s.consume('}') {
			return n, true
		}
		if !s.consume(',') {
			return 0, false
		}
		n++
	}
}

func (s *subscriptionScanner) number() (int, bool) {
	b, start := s.b, s.i
	j := start
	if b[j] == '-' {
		j++
	}
	digits := func() bool {
		k := j
		for j < len(b) && '0' <= b[j] && b[j] <= '9' {
			j++
		}
		return j > k
	}
	switch {
	case j < len(b) && b[j] == '0':
		j++
	case !digits():
		return 0, false
	}
	if j < len(b) && b[j] == '.' {
		j++
		if !digits() {
			return 0, false
		}
	}
	if j < len(b) && (b[j] == 'e' || b[j] == 'E') {
		j++
		if j < len(b) && (b[j] == '+' || b[j] == '-') {
			j++
		}
		if !digits() {
			return 0, false
		}
	}
	s.i = j
	return j - start, true
}

func (s *subscriptionScanner) literal(word string) (int, bool) {
	if len(s.b)-s.i < len(word) || string(s.b[s.i:s.i+len(word)]) != word {
		return 0, false
	}
	s.i += len(word)
	return len(word), true
}

// text scans a string and returns its decoded value.
func (s *subscriptionScanner) text() (string, bool) {
	content, escaped, ok := s.str()
	if !ok {
		return "", false
	}
	if escaped {
		return s.unescape(content)
	}
	return string(content), true
}

// str scans a string and returns its raw content between the quotes and
// whether it holds an escape. It refuses control characters and invalid
// UTF-8, which the generic decoder rejects or rewrites.
func (s *subscriptionScanner) str() (content []byte, escaped, ok bool) {
	s.ws()
	b := s.b
	if s.i >= len(b) || b[s.i] != '"' {
		return nil, false, false
	}
	start := s.i + 1
	for j := start; j < len(b); {
		c := b[j]
		switch {
		case c == '"':
			s.i = j + 1
			return b[start:j], escaped, true
		case c == '\\':
			escaped = true
			if j+1 >= len(b) {
				return nil, false, false
			}
			switch b[j+1] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				j += 2
			case 'u':
				if j+6 > len(b) {
					return nil, false, false
				}
				for _, h := range b[j+2 : j+6] {
					if !('0' <= h && h <= '9' || 'a' <= h && h <= 'f' || 'A' <= h && h <= 'F') {
						return nil, false, false
					}
				}
				j += 6
			default:
				return nil, false, false
			}
		case c < 0x20:
			return nil, false, false
		case c < utf8.RuneSelf:
			j++
		default:
			r, size := utf8.DecodeRune(b[j:])
			if r == utf8.RuneError && size == 1 {
				return nil, false, false
			}
			j += size
		}
	}
	return nil, false, false
}

// unescape decodes the content of a string holding an escape exactly as the
// generic decoder does. It must run right after str. A decoded NUL is refused: the evidence bound rejects
// it, and ids and decisions never need it on the fast path.
func (s *subscriptionScanner) unescape(content []byte) (string, bool) {
	// unescape runs right after str: the quoted string ends at s.i.
	var text string
	if err := json.Unmarshal(s.b[s.i-len(content)-2:s.i], &text); err != nil {
		return "", false
	}
	if strings.IndexByte(text, 0) >= 0 {
		return "", false
	}
	return text, true
}

func (s *subscriptionScanner) ws() {
	for s.i < len(s.b) {
		switch s.b[s.i] {
		case ' ', '\t', '\n', '\r':
			s.i++
		default:
			return
		}
	}
}

func (s *subscriptionScanner) peek(c byte) bool {
	s.ws()
	return s.i < len(s.b) && s.b[s.i] == c
}

func (s *subscriptionScanner) consume(c byte) bool {
	if s.peek(c) {
		s.i++
		return true
	}
	return false
}
