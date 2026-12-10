package quivrplugin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Manifest is what the SDK reads from quivr-plugin.yaml: identity, the
// Plugin API range and all five Contributions. The engine validates the
// whole manifest with `quivr plugin inspect`.
type Manifest struct {
	ID            string `json:"id"`
	Version       string `json:"version"`
	Compatibility struct {
		PluginAPI string `json:"plugin_api"`
	} `json:"compatibility"`
	Contributions map[string]json.RawMessage `json:"contributions"`
	Requires      []Requirement              `json:"requires,omitempty"`
	Configuration *struct {
		Schema        json.RawMessage `json:"schema"`
		ExecutionKeys []string        `json:"execution_keys,omitempty"`
	} `json:"configuration,omitempty"`
	Secrets []struct {
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
		Required    *bool  `json:"required,omitempty"`
	} `json:"secrets,omitempty"`

	// Connector is the decoded connector Contribution, with defaults; nil
	// when the manifest declares none.
	Connector *ConnectorContribution `json:"-"`
	// Ingestion is the decoded ingestion Contribution (Plugin API 0.6), with
	// defaults; nil when the manifest declares none.
	Ingestion *IngestionContribution `json:"-"`
	// Retrieval is the decoded retrieval Contribution (Plugin API 0.7), with
	// defaults; nil when the manifest declares none.
	Retrieval    *RetrievalContribution    `json:"-"`
	Normalizer   *NormalizerContribution   `json:"-"`
	Subscription *SubscriptionContribution `json:"-"`
}

// Requirement declares another retrieval plugin's version range and local profiles.
type Requirement struct {
	Plugin   string   `json:"plugin"`
	Version  string   `json:"version"`
	Profiles []string `json:"profiles"`
}

// RetrievalContribution is the retrieval Contribution of a manifest.
type RetrievalContribution struct {
	Profiles map[string]RetrievalProfile `json:"profiles"`
	Limits   struct {
		MaxRounds        int `json:"max_rounds"`
		MaxRequests      int `json:"max_requests"`
		MaxCandidates    int `json:"max_candidates"`
		MaxResponseBytes int `json:"max_response_bytes"`
	} `json:"limits"`
}

// RetrievalProfile is one declared search profile and its budgets.
type RetrievalProfile struct {
	Description  string  `json:"description,omitempty"`
	MaxLatencyMS int     `json:"max_latency_ms"`
	MaxCostCents float64 `json:"max_cost_cents"`
}

// IngestionContribution is the ingestion Contribution of a manifest.
type IngestionContribution struct {
	Paging         bool             `json:"paging,omitempty"`
	Spaces         map[string]Space `json:"spaces"`
	TimeoutMS      int              `json:"timeout_ms"`
	QueryTimeoutMS int              `json:"query_timeout_ms"`
	Limits         struct {
		MaxSegments      int `json:"max_segments"`
		MaxResponseBytes int `json:"max_response_bytes"`
	} `json:"limits"`
}

// Space is one vector space the plugin declares.
type Space struct {
	Version         string   `json:"version"`
	Model           string   `json:"model"`
	Dimensions      int      `json:"dimensions"`
	Metric          string   `json:"metric"`
	Indexes         []string `json:"indexes"`
	QueryModalities []string `json:"query_modalities"`
	// InputPrice is what embedding text in the space costs (Plugin API 0.9),
	// for the estimate a backfill shows before it starts.
	InputPrice *InputPrice `json:"input_price,omitempty"`
}

// InputPrice is the declared price of embedding text in a vector space.
type InputPrice struct {
	USDPerMillionTokens float64 `json:"usd_per_million_tokens"`
}

// ConnectorContribution is the connector Contribution of a manifest.
type ConnectorContribution struct {
	Kinds     map[string]ConnectorKind `json:"kinds"`
	TimeoutMS int                      `json:"timeout_ms"`
	Limits    struct {
		MaxResponseBytes   int `json:"max_response_bytes"`
		MaxItems           int `json:"max_items"`
		MaxCheckpointBytes int `json:"max_checkpoint_bytes"`
	} `json:"limits"`
	// Attachments, since Plugin API 0.4, lets items carry attachments; the
	// connector then implements AttachmentSource.
	Attachments *AttachmentLimits `json:"attachments,omitempty"`
}

// AttachmentLimits is contributions.connector.attachments, with defaults.
type AttachmentLimits struct {
	MaxBytes  int64 `json:"max_bytes"`
	TimeoutMS int   `json:"timeout_ms"`
}

// ConnectorKind is one declared connector kind.
type ConnectorKind struct {
	Description      string          `json:"description,omitempty"`
	ConfigSchema     json.RawMessage `json:"config_schema"`
	CredentialSchema json.RawMessage `json:"credential_schema,omitempty"`
	// CredentialRequired false makes the declared credential optional: an
	// instance without one is invoked with a null credential (default true).
	CredentialRequired     *bool         `json:"credential_required,omitempty"`
	DefaultIntervalSeconds int           `json:"default_interval_seconds"`
	Modes                  []string      `json:"modes,omitempty"`
	API                    *ConnectorAPI `json:"api,omitempty"`
}

// ConnectorAPI declares the secure routes served by a push kind (since 0.11).
// Signature policies require Plugin API 0.12.
type ConnectorAPI struct {
	Routes []ConnectorAPIRoute `json:"routes"`
}
type ConnectorAPIRoute struct {
	Name          string              `json:"name"`
	Method        string              `json:"method"`
	Path          string              `json:"path"`
	Auth          string              `json:"auth"`
	RequestSchema json.RawMessage     `json:"request_schema,omitempty"`
	Signature     *ConnectorSignature `json:"signature,omitempty"`
}

// Pushes reports whether the kind declares the push mode (Plugin API 0.5):
// its implementation then also implements Receiver.
func (k ConnectorKind) Pushes() bool {
	for _, mode := range k.Modes {
		if mode == "push" {
			return true
		}
	}
	return false
}

// Output bounds, as in the contract.
const (
	DefaultMaxResponseBytes = 4 << 20
	EngineMaxResponseBytes  = 16 << 20
	DefaultMaxItems         = 100
	MaxCheckpointBytes      = 64 << 10 // default; limits.max_checkpoint_bytes raises it
	MaxDeclaredCheckpoint   = 1 << 20
	MaxDiagnosticsBytes     = 16 << 10
	// MaxAttachmentBytes is the engine's cap on one attachment.
	MaxAttachmentBytes int64 = 25 << 20
)

// ConnectorSignature declares engine freshness and replay protection (since 0.12).
type ConnectorSignature struct {
	Header          string `json:"header"`
	TimestampHeader string `json:"timestamp_header,omitempty"`
	WindowSeconds   int    `json:"window_seconds"`
}

type loadedManifest struct {
	Manifest
	raw        []byte
	doc        []byte // JSON equivalent of the YAML
	digest     string
	pluginAPI  string
	maxBytes   int
	maxItems   int
	maxCheckpt int
	timeoutDur time.Duration
}

func loadManifest(path string) (*loadedManifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	var parsed any
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	doc, err := json.Marshal(normalizeYAML(parsed))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := validate("plugins/v0/plugin-manifest.schema.json", doc); err != nil {
		return nil, fmt.Errorf("%s does not match the manifest schema (run quivr plugin inspect): %w", path, err)
	}
	sum := sha256.Sum256(raw)
	m := &loadedManifest{raw: raw, doc: doc, digest: "sha256:" + hex.EncodeToString(sum[:])}
	if err := json.Unmarshal(doc, &m.Manifest); err != nil {
		return nil, err
	}
	for name := range m.Contributions {
		if name != "connector" && name != "ingestion" && name != "retrieval" && name != "normalizer" && name != "subscription" {
			return nil, fmt.Errorf("%s declares the %s Contribution; this SDK does not serve that Contribution", path, name)
		}
	}
	api, ok, err := negotiate(m.Compatibility.PluginAPI)
	if err != nil {
		return nil, fmt.Errorf("%s: compatibility.plugin_api: %w", path, err)
	}
	if !ok {
		return nil, fmt.Errorf("%s: no Plugin API version this SDK serves (%s) satisfies the range %q", path, strings.Join(SupportedPluginAPIVersions, ", "), m.Compatibility.PluginAPI)
	}
	m.pluginAPI = api
	features := resolveAPIFeatures(api)
	if len(m.Requires) > 0 && !features.speaks("profile_candidates") {
		return nil, fmt.Errorf("requires needs Plugin API %s", FeatureSince["profile_candidates"])
	}
	if raw, ok := m.Contributions["normalizer"]; ok {
		n := &NormalizerContribution{}
		if err := json.Unmarshal(raw, n); err != nil {
			return nil, err
		}
		if n.TimeoutMS == 0 {
			n.TimeoutMS = 30000
		}
		if n.Limits.MaxResponseBytes == 0 {
			n.Limits.MaxResponseBytes = DefaultMaxResponseBytes
		}
		n.Limits.MaxResponseBytes = min(n.Limits.MaxResponseBytes, EngineMaxResponseBytes)
		if n.Limits.MaxParts == 0 {
			n.Limits.MaxParts = 256
		}
		m.Normalizer = n
	}
	if raw, ok := m.Contributions["subscription"]; ok {
		if !features.speaks("subscription") {
			return nil, fmt.Errorf("subscription requires Plugin API %s", FeatureSince["subscription"])
		}
		n := &SubscriptionContribution{}
		if err := json.Unmarshal(raw, n); err != nil {
			return nil, err
		}
		if n.TimeoutMS == 0 {
			n.TimeoutMS = 30000
		}
		if n.MaxBatchSize == 0 {
			n.MaxBatchSize = 32
		}
		if n.Limits.MaxResponseBytes == 0 {
			n.Limits.MaxResponseBytes = DefaultMaxResponseBytes
		}
		n.Limits.MaxResponseBytes = min(n.Limits.MaxResponseBytes, EngineMaxResponseBytes)
		if _, err := compileDeclared(n.ExpressionSchema); err != nil {
			return nil, fmt.Errorf("expression_schema: %w", err)
		}
		if len(n.ConfigurationSchema) > 0 {
			if _, err := compileDeclared(n.ConfigurationSchema); err != nil {
				return nil, fmt.Errorf("subscription configuration_schema: %w", err)
			}
		}
		if n.Vectors != nil && !features.speaks("subscription_vectors") {
			return nil, fmt.Errorf("subscription vectors require Plugin API %s", FeatureSince["subscription_vectors"])
		}
		if n.Vectors != nil && len(n.Vectors.QueryExpressionSchema) > 0 {
			if _, err := compileDeclared(n.Vectors.QueryExpressionSchema); err != nil {
				return nil, fmt.Errorf("subscription query_expression_schema: %w", err)
			}
		}
		m.Subscription = n
	}
	if raw, ok := m.Contributions["ingestion"]; ok {
		if !features.speaks("ingestion") {
			return nil, fmt.Errorf("%s: the plugin_api range %q must admit Plugin API %s, which introduced ingestion", path, m.Compatibility.PluginAPI, FeatureSince["ingestion"])
		}
		in := &IngestionContribution{}
		if err := json.Unmarshal(raw, in); err != nil {
			return nil, err
		}
		if in.Paging && !features.speaks("ingestion_pages") {
			return nil, fmt.Errorf("ingestion pages require Plugin API %s", FeatureSince["ingestion_pages"])
		}
		for spaceID, space := range in.Spaces {
			for _, idx := range space.Indexes {
				if idx == "image" && !features.speaks("multimodal_ingestion") {
					return nil, fmt.Errorf("vector space %q indexes image content, which requires Plugin API %s", spaceID, FeatureSince["multimodal_ingestion"])
				}
			}
			if slices.Contains(space.QueryModalities, "image") && !features.speaks("multimodal_query") {
				return nil, fmt.Errorf("vector space %q encodes image queries, which requires Plugin API %s", spaceID, FeatureSince["multimodal_query"])
			}
		}
		if in.TimeoutMS == 0 {
			in.TimeoutMS = 30000
		}
		if in.QueryTimeoutMS == 0 {
			in.QueryTimeoutMS = 2000
		}
		if in.Limits.MaxSegments == 0 {
			in.Limits.MaxSegments = 256
		}
		if in.Limits.MaxResponseBytes == 0 || in.Limits.MaxResponseBytes > EngineMaxResponseBytes {
			in.Limits.MaxResponseBytes = EngineMaxResponseBytes
		}
		m.Ingestion = in
	}
	if raw, ok := m.Contributions["retrieval"]; ok {
		if !features.speaks("retrieval") {
			return nil, fmt.Errorf("%s: the plugin_api range %q must admit Plugin API %s, which introduced retrieval", path, m.Compatibility.PluginAPI, FeatureSince["retrieval"])
		}
		rc := &RetrievalContribution{}
		if err := json.Unmarshal(raw, rc); err != nil {
			return nil, err
		}
		if rc.Limits.MaxRounds == 0 {
			rc.Limits.MaxRounds = 3
		}
		if rc.Limits.MaxRequests == 0 {
			rc.Limits.MaxRequests = 4
		}
		if rc.Limits.MaxCandidates == 0 {
			rc.Limits.MaxCandidates = 50
		}
		if rc.Limits.MaxCandidates > 100 && !strictlySpeaksRange(m.Compatibility.PluginAPI, "deep_candidate_pools") {
			return nil, fmt.Errorf("%s: contributions.retrieval.limits.max_candidates above 100 requires a plugin_api range admitting only Plugin API %s or later", path, FeatureSince["deep_candidate_pools"])
		}
		if rc.Limits.MaxResponseBytes == 0 {
			rc.Limits.MaxResponseBytes = 1 << 20
		}
		m.Retrieval = rc
	}
	raw0, ok := m.Contributions["connector"]
	if !ok {
		if len(m.Contributions) == 0 {
			return nil, fmt.Errorf("%s declares no Contribution", path)
		}
		return m, nil
	}
	m.Connector = &ConnectorContribution{}
	if err := json.Unmarshal(raw0, m.Connector); err != nil {
		return nil, err
	}
	c := m.Connector
	if c.TimeoutMS == 0 {
		c.TimeoutMS = 30000
	}
	m.timeoutDur = time.Duration(c.TimeoutMS) * time.Millisecond
	m.maxBytes = min(DefaultMaxResponseBytes, EngineMaxResponseBytes)
	if c.Limits.MaxResponseBytes > 0 {
		m.maxBytes = min(c.Limits.MaxResponseBytes, EngineMaxResponseBytes)
	}
	m.maxItems = DefaultMaxItems
	if c.Limits.MaxItems > 0 {
		m.maxItems = c.Limits.MaxItems
	}
	m.maxCheckpt = MaxCheckpointBytes
	if c.Limits.MaxCheckpointBytes > 0 {
		m.maxCheckpt = min(c.Limits.MaxCheckpointBytes, MaxDeclaredCheckpoint)
	}
	if a := c.Attachments; a != nil {
		if a.MaxBytes <= 0 || a.MaxBytes > MaxAttachmentBytes {
			a.MaxBytes = MaxAttachmentBytes
		}
		if a.TimeoutMS <= 0 || a.TimeoutMS > 120000 {
			a.TimeoutMS = 120000
		}
	}
	if !features.speaks("connector") {
		return nil, fmt.Errorf("%s: the plugin_api range %q must admit Plugin API %s, which introduced connectors", path, m.Compatibility.PluginAPI, FeatureSince["connector"])
	}
	if c.Attachments != nil && !features.speaks("attachments") {
		return nil, fmt.Errorf("%s: contributions.connector.attachments needs a plugin_api range that admits Plugin API %s", path, FeatureSince["attachments"])
	}
	for name, kind := range c.Kinds {
		if kind.API != nil && (!kind.Pushes() || !features.speaks("connector_api")) {
			return nil, fmt.Errorf("%s: kind %s API routes require push and Plugin API %s", path, name, FeatureSince["connector_api"])
		}
		if kind.API != nil {
			for _, route := range kind.API.Routes {
				if route.Auth == "instance_token" && !features.speaks("instance_token") {
					return nil, fmt.Errorf("%s: kind %s instance_token requires Plugin API %s", path, name, FeatureSince["instance_token"])
				}
				if route.Auth == "signature" && !features.speaks("connector_signature") {
					return nil, fmt.Errorf("%s: signature routes require Plugin API %s", path, FeatureSince["connector_signature"])
				}
			}
		}
		if kind.Pushes() && !features.speaks("push") {
			return nil, fmt.Errorf("%s: kind %s declares the push mode, which needs a plugin_api range that admits Plugin API %s", path, name, FeatureSince["push"])
		}
	}
	return m, nil
}

func normalizeYAML(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = normalizeYAML(val)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[fmt.Sprint(k)] = normalizeYAML(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = normalizeYAML(val)
		}
		return out
	case time.Time:
		return t.Format(time.RFC3339Nano)
	}
	return v
}

var comparator = regexp.MustCompile(`^(>=|<=|>|<|=)?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// negotiate returns the highest supported Plugin API version the range
// admits (see "Version ranges" in contracts/plugins/v0/README.md).
func negotiate(r string) (string, bool, error) {
	fields := strings.Fields(r)
	if len(fields) == 0 {
		return "", false, fmt.Errorf("empty range")
	}
	type cmp struct{ op, version string }
	var cmps []cmp
	for _, f := range fields {
		m := comparator.FindStringSubmatch(f)
		if m == nil {
			return "", false, fmt.Errorf("%q is not a comparator", f)
		}
		cmps = append(cmps, cmp{m[1], m[2] + "." + m[3] + "." + m[4]})
	}
	for i := len(SupportedPluginAPIVersions) - 1; i >= 0; i-- {
		v := SupportedPluginAPIVersions[i]
		ok := true
		for _, c := range cmps {
			d := compareVersions(v, c.version)
			switch c.op {
			case ">=":
				ok = ok && d >= 0
			case ">":
				ok = ok && d > 0
			case "<=":
				ok = ok && d <= 0
			case "<":
				ok = ok && d < 0
			default:
				ok = ok && d == 0
			}
		}
		if ok {
			return v, true, nil
		}
	}
	return "", false, nil
}

// strictlySpeaksRange reports whether every supported Plugin API version
// admitted by r (and at least one) speaks feature.
func strictlySpeaksRange(r, feature string) bool {
	fields := strings.Fields(r)
	if len(fields) == 0 {
		return false
	}
	type cmp struct{ op, version string }
	var cmps []cmp
	for _, f := range fields {
		m := comparator.FindStringSubmatch(f)
		if m == nil {
			return false
		}
		cmps = append(cmps, cmp{m[1], m[2] + "." + m[3] + "." + m[4]})
	}
	admitted := false
	for _, v := range SupportedPluginAPIVersions {
		ok := true
		for _, c := range cmps {
			d := compareVersions(v, c.version)
			switch c.op {
			case ">=":
				ok = ok && d >= 0
			case ">":
				ok = ok && d > 0
			case "<=":
				ok = ok && d <= 0
			case "<":
				ok = ok && d < 0
			default:
				ok = ok && d == 0
			}
		}
		if !ok {
			continue
		}
		admitted = true
		if !resolveAPIFeatures(v).speaks(feature) {
			return false
		}
	}
	return admitted
}

// compareVersions orders MAJOR.MINOR.PATCH release versions.
func compareVersions(a, b string) int {
	for i := 0; i < 3; i++ {
		aDot, bDot := strings.IndexByte(a, '.'), strings.IndexByte(b, '.')
		ax, bx := a, b
		if aDot >= 0 {
			ax = a[:aDot]
		}
		if bDot >= 0 {
			bx = b[:bDot]
		}
		x, _ := strconv.Atoi(ax)
		y, _ := strconv.Atoi(bx)
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
		if aDot >= 0 {
			a = a[aDot+1:]
		} else {
			a = ""
		}
		if bDot >= 0 {
			b = b[bDot+1:]
		} else {
			b = ""
		}
	}
	return 0
}

// compactLen returns the length of a JSON value once compacted. It scans raw
// bytes in place instead of growing a temporary buffer. When the value has
// insignificant whitespace, compactJSONValid confirms that scan's count is the
// compacted length; invalid JSON keeps the legacy fallback of the raw length.
func compactLen(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	length, spaced, inString, escaped := len(raw), false, false, false
	for _, c := range raw {
		if inString {
			if escaped {
				escaped = false
				continue
			}
			switch c {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case ' ', '\t', '\r', '\n':
			length--
			spaced = true
		}
	}
	if !spaced || compactJSONValid(raw) {
		return length
	}
	return len(raw)
}

const compactJSONMaxDepth = 10000

// compactJSONValid reports whether raw is one JSON value, matching
// encoding/json's scanner: invalid UTF-8 inside strings is allowed, control
// bytes are not, and values may nest up to compactJSONMaxDepth levels.
func compactJSONValid(raw []byte) bool {
	i := compactJSONSpace(raw, 0)
	i, ok := compactJSONValue(raw, i, 0)
	if !ok {
		return false
	}
	return compactJSONSpace(raw, i) == len(raw)
}

func compactJSONSpace(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func compactJSONValue(b []byte, i, depth int) (int, bool) {
	if i >= len(b) {
		return i, false
	}
	switch b[i] {
	case '{':
		return compactJSONObject(b, i+1, depth)
	case '[':
		return compactJSONArray(b, i+1, depth)
	case '"':
		return compactJSONString(b, i+1)
	case 't':
		return compactJSONLiteral(b, i, "true")
	case 'f':
		return compactJSONLiteral(b, i, "false")
	case 'n':
		return compactJSONLiteral(b, i, "null")
	}
	if b[i] == '-' || '0' <= b[i] && b[i] <= '9' {
		return compactJSONNumber(b, i)
	}
	return i, false
}

func compactJSONObject(b []byte, i, depth int) (int, bool) {
	if depth >= compactJSONMaxDepth {
		return i, false
	}
	i = compactJSONSpace(b, i)
	if i < len(b) && b[i] == '}' {
		return i + 1, true
	}
	for {
		i = compactJSONSpace(b, i)
		if i >= len(b) || b[i] != '"' {
			return i, false
		}
		var ok bool
		if i, ok = compactJSONString(b, i+1); !ok {
			return i, false
		}
		i = compactJSONSpace(b, i)
		if i >= len(b) || b[i] != ':' {
			return i, false
		}
		i = compactJSONSpace(b, i+1)
		if i, ok = compactJSONValue(b, i, depth+1); !ok {
			return i, false
		}
		i = compactJSONSpace(b, i)
		if i >= len(b) {
			return i, false
		}
		switch b[i] {
		case ',':
			i++
		case '}':
			return i + 1, true
		default:
			return i, false
		}
	}
}

func compactJSONArray(b []byte, i, depth int) (int, bool) {
	if depth >= compactJSONMaxDepth {
		return i, false
	}
	i = compactJSONSpace(b, i)
	if i < len(b) && b[i] == ']' {
		return i + 1, true
	}
	for {
		var ok bool
		if i, ok = compactJSONValue(b, i, depth+1); !ok {
			return i, false
		}
		i = compactJSONSpace(b, i)
		if i >= len(b) {
			return i, false
		}
		switch b[i] {
		case ',':
			i = compactJSONSpace(b, i+1)
		case ']':
			return i + 1, true
		default:
			return i, false
		}
	}
}

func compactJSONString(b []byte, i int) (int, bool) {
	for i < len(b) {
		switch c := b[i]; {
		case c == '"':
			return i + 1, true
		case c == '\\':
			i++
			if i >= len(b) {
				return i, false
			}
			switch b[i] {
			case 'b', 'f', 'n', 'r', 't', '\\', '/', '"':
				i++
			case 'u':
				if i+4 >= len(b) {
					return i, false
				}
				for _, h := range b[i+1 : i+5] {
					if !('0' <= h && h <= '9' || 'a' <= h && h <= 'f' || 'A' <= h && h <= 'F') {
						return i, false
					}
				}
				i += 5
			default:
				return i, false
			}
		case c < 0x20:
			return i, false
		default:
			i++
		}
	}
	return i, false
}

func compactJSONNumber(b []byte, i int) (int, bool) {
	if b[i] == '-' {
		i++
		if i >= len(b) {
			return i, false
		}
	}
	switch {
	case b[i] == '0':
		i++
	case '1' <= b[i] && b[i] <= '9':
		for i < len(b) && '0' <= b[i] && b[i] <= '9' {
			i++
		}
	default:
		return i, false
	}
	if i < len(b) && b[i] == '.' {
		i++
		if i >= len(b) || b[i] < '0' || b[i] > '9' {
			return i, false
		}
		for i < len(b) && '0' <= b[i] && b[i] <= '9' {
			i++
		}
	}
	if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < len(b) && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i >= len(b) || b[i] < '0' || b[i] > '9' {
			return i, false
		}
		for i < len(b) && '0' <= b[i] && b[i] <= '9' {
			i++
		}
	}
	return i, true
}

func compactJSONLiteral(b []byte, i int, literal string) (int, bool) {
	if len(b)-i < len(literal) || string(b[i:i+len(literal)]) != literal {
		return i, false
	}
	return i + len(literal), true
}
