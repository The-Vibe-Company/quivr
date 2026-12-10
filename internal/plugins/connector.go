package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"unicode/utf8"
	"unsafe"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Connector output bounds the schema cannot express. They mirror what the
// core stores: an Acquisition Checkpoint and Connector Health diagnostics. A
// manifest may raise the checkpoint bound up to MaxDeclaredCheckpointBytes
// with limits.max_checkpoint_bytes (since Plugin API 0.3.1).
const (
	DefaultMaxCheckpointBytes  = 64 << 10
	MaxDeclaredCheckpointBytes = 1 << 20
	MaxDiagnosticsBytes        = 16 << 10
)

// Connector error classes (error envelope class, since Plugin API 0.3). They
// map one to one to the core connector error classes.
const (
	ClassAccess    = "access"
	ClassTransient = "transient"
	ClassSource    = "source"
)

// Issue codes for connector requests and output.
const (
	CodeInvalidItem         = "invalid_item"
	CodeDuplicateRecordKey  = "duplicate_record_key"
	CodeBlobPartNotAllowed  = "blob_part_not_allowed"
	CodeTooManyItems        = "too_many_items"
	CodeCheckpointTooLarge  = "checkpoint_too_large"
	CodeDiagnosticsTooLarge = "diagnostics_too_large"
	CodeInvalidNotDue       = "invalid_not_due"
	CodeUnknownKind         = "unknown_kind"
	CodeInvalidConfig       = "invalid_config"
	CodeInvalidCredential   = "invalid_credential"
	CodeWrongErrorClass     = "wrong_error_class"
	// CodeAttachmentsUnsupported: items carry attachments but the manifest
	// declares no contributions.connector.attachments (Plugin API 0.4).
	CodeAttachmentsUnsupported           = "attachments_unsupported"
	CodeSubmissionConcurrencyUnsupported = "submission_concurrency_unsupported"
	CodeAttachmentOnlyUnsupported        = "attachment_only_unsupported"
	CodeCompanionsUnsupported            = "companions_unsupported"
	CodeOrderedRecordsUnsupported        = "ordered_records_unsupported"
	// CodeAttachmentTooLarge: an exact attachment size above the effective
	// attachments.max_bytes.
	CodeAttachmentTooLarge = "attachment_too_large"
)

// AttachmentMaxBytes is the effective attachment size cap: the declared
// attachments.max_bytes, capped by the engine's MaxAttachmentBytes. It is 0
// when the manifest declares no attachments.
func AttachmentMaxBytes(m *Manifest) int64 {
	if m == nil || m.Contributions.Connector == nil || m.Contributions.Connector.Attachments == nil {
		return 0
	}
	if limit := m.Contributions.Connector.Attachments.MaxBytes; limit > 0 {
		return min(limit, MaxAttachmentBytes)
	}
	return MaxAttachmentBytes
}

// AttachmentTimeoutMS is the effective deadline of one attachment invocation
// in milliseconds: the declared attachments.timeout_ms, capped by the engine.
func AttachmentTimeoutMS(m *Manifest) int {
	if m == nil || m.Contributions.Connector == nil || m.Contributions.Connector.Attachments == nil || m.Contributions.Connector.Attachments.TimeoutMS <= 0 {
		return DefaultAttachmentTimeoutMS
	}
	return min(m.Contributions.Connector.Attachments.TimeoutMS, DefaultAttachmentTimeoutMS)
}

// ConnectorMaxResponseBytes is the response bound for a connector: the declared
// max_response_bytes (or its default), capped by EngineMaxResponseBytes.
func ConnectorMaxResponseBytes(m *Manifest) int {
	limit := DefaultMaxResponseBytes
	if m != nil && m.Contributions.Connector != nil && m.Contributions.Connector.Limits.MaxResponseBytes > 0 {
		limit = m.Contributions.Connector.Limits.MaxResponseBytes
	}
	return min(limit, EngineMaxResponseBytes)
}

// ConnectorMaxItems is the declared max_items, or its default.
func ConnectorMaxItems(m *Manifest) int {
	if m != nil && m.Contributions.Connector != nil && m.Contributions.Connector.Limits.MaxItems > 0 {
		return m.Contributions.Connector.Limits.MaxItems
	}
	return DefaultMaxItems
}

// ConnectorMaxCheckpointBytes is the declared max_checkpoint_bytes, or its
// default.
func ConnectorMaxCheckpointBytes(m *Manifest) int {
	if m != nil && m.Contributions.Connector != nil && m.Contributions.Connector.Limits.MaxCheckpointBytes > 0 {
		return min(m.Contributions.Connector.Limits.MaxCheckpointBytes, MaxDeclaredCheckpointBytes)
	}
	return DefaultMaxCheckpointBytes
}

// ConnectorItem is one decoded item of a valid fetch response.
type ConnectorItem struct {
	RecordKey      string                `json:"record_key"`
	Revision       string                `json:"revision,omitempty"`
	SourcePosition string                `json:"source_position,omitempty"`
	Content        json.RawMessage       `json:"content,omitempty"`
	Extensions     content.Extensions    `json:"extensions,omitempty"`
	Withdraw       bool                  `json:"withdraw,omitempty"`
	Attachments    []ConnectorAttachment `json:"attachments,omitempty"`
}

// ConnectorAttachment is an attachment descriptor: a binary Part whose bytes
// the core asks for later.
type ConnectorAttachment struct {
	Key        string             `json:"key"`
	ParentKey  string             `json:"parent_key,omitempty"`
	Role       string             `json:"role"`
	MediaType  string             `json:"media_type"`
	SizeBytes  *int64             `json:"size_bytes,omitempty"`
	SHA256     string             `json:"sha256,omitempty"`
	Extensions content.Extensions `json:"extensions,omitempty"`
	Ref        string             `json:"ref"`
}

// ConnectorPage is a decoded valid fetch response.
type ConnectorPage struct {
	SubmissionConcurrency   int             `json:"submission_concurrency,omitempty"`
	AllowRepeatedRecordKeys *bool           `json:"allow_repeated_record_keys,omitempty"`
	Items                   []ConnectorItem `json:"items"`
	Checkpoint              json.RawMessage `json:"checkpoint"`
	More                    bool            `json:"more"`
	Reads                   int64           `json:"reads,omitempty"`
	Diagnostics             json.RawMessage `json:"diagnostics,omitempty"`
	Notice                  string          `json:"notice,omitempty"`
	NotDue                  bool            `json:"not_due,omitempty"`
	// Push is a push kind's report on its push channel (Plugin API 0.5).
	Push *ConnectorPushStatus `json:"push,omitempty"`
}

// CheckConnectorOutput judges a 200 fetch response for the API the peer serves,
// exactly as the engine does
// before it accepts any item: the response bound, the response schema
// (unknown fields are rejected), the declared max_items and
// max_checkpoint_bytes, the diagnostics bound, not_due coherence against the request's checkpoint,
// then per item: exactly one of content and withdraw, unique Record Keys unless
// the page opts into ordered revisions,
// attachments only beside a Manifest, the engine's structural Manifest rules
// with the attachments as Parts, no Blob Parts, and extensions only in
// namespaces and schema versions the manifest declares.
func CheckConnectorOutput(ctx context.Context, raw []byte, requestCheckpoint json.RawMessage, m *Manifest, api string) []Issue {
	if limit := ConnectorMaxResponseBytes(m); len(raw) > limit {
		return []Issue{{Code: CodeResponseTooLarge, Message: fmt.Sprintf("the response is %d bytes; the limit is %d (declared max_response_bytes, capped by the engine at %d)", len(raw), limit, EngineMaxResponseBytes)}}
	}
	// One strict pass decodes a schema-valid page together with every item's
	// content. Anything it cannot prove valid, from a schema violation to a
	// duplicate member, takes the canonical path so issues stay identical.
	page, contents, ok := decodeFetchPageStrict(raw)
	if !ok {
		if issues := ValidateDocument("connector-fetch-response.schema.json", raw); len(issues) > 0 {
			for index := range issues {
				if issues[index].Path == "/submission_concurrency" {
					issues[index].Message = "submission_concurrency must be an integer from 1 to 32; omit it for serial submission: " + issues[index].Message
				}
			}
			return issues
		}
		page = ConnectorPage{}
		if err := json.Unmarshal(raw, &page); err != nil {
			return []Issue{{Code: CodeSchema, Message: err.Error()}}
		}
		contents = nil
	}
	var issues []Issue
	if page.SubmissionConcurrency != 0 && !ResolveAPI(api).Speaks(FeatureConnectorSubmissionConcurrency) {
		issues = append(issues, Issue{Code: CodeSubmissionConcurrencyUnsupported, Path: "/submission_concurrency", Message: "submission_concurrency requires Plugin API " + FeatureSince(FeatureConnectorSubmissionConcurrency)})
	}
	ordered := ResolveAPI(api).Speaks(FeatureConnectorOrderedRecords)
	if page.AllowRepeatedRecordKeys != nil && !ordered {
		issues = append(issues, Issue{Code: CodeOrderedRecordsUnsupported, Path: "/allow_repeated_record_keys", Message: "allow_repeated_record_keys requires Plugin API " + FeatureSince(FeatureConnectorOrderedRecords)})
	}
	if limit := ConnectorMaxItems(m); len(page.Items) > limit {
		issues = append(issues, Issue{Code: CodeTooManyItems, Path: "/items",
			Message: fmt.Sprintf("%d items exceed the declared max_items %d; answer more: true and return the rest on the next page", len(page.Items), limit)})
	}
	if limit, n := ConnectorMaxCheckpointBytes(m), compactLen(page.Checkpoint); n > limit {
		issues = append(issues, Issue{Code: CodeCheckpointTooLarge, Path: "/checkpoint",
			Message: fmt.Sprintf("the checkpoint serializes to %d bytes; the limit is %d (declared max_checkpoint_bytes, at most %d)", n, limit, MaxDeclaredCheckpointBytes)})
	}
	if n := compactLen(page.Diagnostics); n > MaxDiagnosticsBytes {
		issues = append(issues, Issue{Code: CodeDiagnosticsTooLarge, Path: "/diagnostics",
			Message: fmt.Sprintf("diagnostics serialize to %d bytes; the core stores at most %d", n, MaxDiagnosticsBytes)})
	}
	if page.NotDue && (len(page.Items) > 0 || page.More || !SameJSON(page.Checkpoint, requestCheckpoint)) {
		issues = append(issues, Issue{Code: CodeInvalidNotDue, Path: "/not_due",
			Message: "not_due: true skips the run: answer no items, more: false and the request's checkpoint unchanged"})
	}
	for index, item := range page.Items {
		if len(item.Attachments) == 0 {
			continue
		}
		// The content decodes once per item, and only when it is needed.
		empty := emptyManifest(item.Content, contentAt(contents, index))
		if empty && !ResolveAPI(api).Speaks(FeatureConnectorAttachmentOnly) {
			issues = append(issues, Issue{Code: CodeAttachmentOnlyUnsupported, Path: itemPath(index) + "/content/parts", Message: "attachment-only Manifests require Plugin API " + FeatureSince(FeatureConnectorAttachmentOnly)})
		}
		if empty && hasCompanion(item.Attachments) && !ResolveAPI(api).Speaks(FeatureCompanionAttachments) {
			issues = append(issues, Issue{Code: CodeCompanionsUnsupported, Path: itemPath(index) + "/attachments", Message: "companion attachments beside a source attachment require Plugin API " + FeatureSince(FeatureCompanionAttachments)})
		}
	}
	issues = append(issues, pushStatusIssues(page.Push, m)...)
	return append(issues, checkDecodedItems(ctx, page.Items, contents, m, ordered && page.AllowRepeatedRecordKeys != nil && *page.AllowRepeatedRecordKeys)...)
}

// decodedContent is an item's content decoded by the strict pass: exactly
// what json.Unmarshal yields into content.Text and, for kind manifest, into
// content.Manifest.
type decodedContent struct {
	text     content.Text
	manifest content.Manifest
}

func contentAt(contents []*decodedContent, index int) *decodedContent {
	if index < len(contents) {
		return contents[index]
	}
	return nil
}

// emptyManifest reports whether raw decodes as a Manifest without Parts.
func emptyManifest(raw json.RawMessage, decoded *decodedContent) bool {
	if decoded != nil {
		return decoded.manifest.Kind == "manifest" && len(decoded.manifest.Parts) == 0
	}
	var manifest content.Manifest
	return json.Unmarshal(raw, &manifest) == nil && manifest.Kind == "manifest" && len(manifest.Parts) == 0
}

func itemPath(index int) string { return "/items/" + strconv.Itoa(index) }

// checkItems judges every item of a fetch page or a delivery: unique Record
// Keys unless fetch explicitly enables ordered revisions, attachments only when the manifest declares them and within their
// size cap, then each item's content and extensions.
func checkItems(ctx context.Context, items []ConnectorItem, m *Manifest, allowRepeated bool) []Issue {
	return checkDecodedItems(ctx, items, nil, m, allowRepeated)
}

// checkDecodedItems is checkItems with the contents the strict pass already
// decoded; a nil entry decodes the item's content as before.
func checkDecodedItems(ctx context.Context, items []ConnectorItem, contents []*decodedContent, m *Manifest, allowRepeated bool) []Issue {
	var issues []Issue
	validator := newDeclaredExtensions(m)
	seen := make(map[string]int, len(items))
	for i := range items {
		item := &items[i]
		if first, dup := seen[item.RecordKey]; dup && !allowRepeated {
			issues = append(issues, Issue{Code: CodeDuplicateRecordKey, Path: itemPath(i) + "/record_key",
				Message: fmt.Sprintf("Record Key %q is also item %d of this page; return each item once per page", item.RecordKey, first)})
			continue
		}
		seen[item.RecordKey] = i
		if len(item.Attachments) > 0 && !item.Withdraw {
			if limit := AttachmentMaxBytes(m); limit == 0 {
				issues = append(issues, Issue{Code: CodeAttachmentsUnsupported, Path: itemPath(i) + "/attachments",
					Message: fmt.Sprintf("item %q carries attachments, which need contributions.connector.attachments in the manifest (Plugin API 0.4)", item.RecordKey)})
				continue
			} else if issue := attachmentSizeIssue(item.Attachments, limit); issue != nil {
				issue.Path = itemPath(i) + issue.Path
				issues = append(issues, *issue)
				continue
			}
		}
		if issue := checkConnectorItem(ctx, item, contentAt(contents, i), validator); issue != nil {
			issue.Path = itemPath(i) + issue.Path
			issues = append(issues, *issue)
		}
	}
	return issues
}

func checkConnectorItem(ctx context.Context, item *ConnectorItem, decoded *decodedContent, validator *declaredExtensions) *Issue {
	hasContent := len(item.Content) > 0 && string(item.Content) != "null"
	switch {
	case item.Withdraw && hasContent:
		return &Issue{Code: CodeInvalidItem, Message: fmt.Sprintf("item %q has content and withdraw: true; a withdrawal carries no content", item.RecordKey)}
	case item.Withdraw && (len(item.Attachments) > 0 || len(item.Extensions) > 0):
		return &Issue{Code: CodeInvalidItem, Message: fmt.Sprintf("item %q is withdrawn and carries attachments or extensions; a withdrawal carries only its Record Key", item.RecordKey)}
	case item.Withdraw:
		return nil
	case !hasContent:
		return &Issue{Code: CodeInvalidItem, Message: fmt.Sprintf("item %q has neither content nor withdraw: true", item.RecordKey)}
	}
	var text content.Text
	if decoded != nil {
		text = decoded.text
	} else if err := json.Unmarshal(item.Content, &text); err != nil {
		return &Issue{Code: CodeSchema, Path: "/content", Message: err.Error()}
	}
	if text.Kind == "text" {
		if len(item.Attachments) > 0 {
			return &Issue{Code: CodeInvalidItem, Path: "/attachments",
				Message: fmt.Sprintf("item %q has attachments beside text content; attachments are Parts of a Manifest, so answer content kind manifest", item.RecordKey)}
		}
		if !content.ValidText(text.Text) {
			return &Issue{Code: CodeInvalidItem, Path: "/content/text", Message: fmt.Sprintf("item %q text must be valid UTF-8 without NUL", item.RecordKey)}
		}
	} else {
		var manifest content.Manifest
		if decoded != nil {
			manifest = decoded.manifest
		} else if err := json.Unmarshal(item.Content, &manifest); err != nil {
			return &Issue{Code: CodeSchema, Path: "/content", Message: err.Error()}
		}
		if len(manifest.Parts) == 0 && len(item.Attachments) > 0 {
			shapes := make([]content.RawInputAttachment, len(item.Attachments))
			for i, at := range item.Attachments {
				shapes[i] = content.RawInputAttachment{Key: at.Key, Role: at.Role, ParentKey: at.ParentKey, Extensions: len(at.Extensions) != 0}
			}
			if content.CheckRawInput(shapes, true) != nil || len(manifest.Relations) != 0 {
				return &Issue{Code: CodeInvalidItem, Path: "/attachments", Message: fmt.Sprintf("attachment-only input requires one attachment with key and role source first, then at most %d attachments with role companion and their own keys (Plugin API 0.26.0), no parent or Part extensions, and no relations", content.MaxCompanions)}
			}
		}
		declared := len(manifest.Parts)
		// The core appends each attachment as a Blob Part once its bytes are
		// stored, so the combined Manifest must hold: unique keys, known and
		// acyclic parents, the Part count bound.
		if len(item.Attachments) > 0 {
			// A fresh slice: the decoded Parts are never appended to.
			parts := make([]content.Part, len(manifest.Parts), len(manifest.Parts)+len(item.Attachments))
			copy(parts, manifest.Parts)
			for _, at := range item.Attachments {
				parts = append(parts, content.Part{Key: at.Key, ParentKey: at.ParentKey, Role: at.Role,
					Content: content.Text{Kind: "blob", BlobID: "attachment", MediaType: at.MediaType}, Extensions: at.Extensions})
			}
			manifest.Parts = parts
		}
		// Part paths are formatted only for a Part that has an issue.
		prefix := func(i int) string {
			if i >= declared {
				return "/attachments/" + strconv.Itoa(i-declared)
			}
			return "/content/parts/" + strconv.Itoa(i)
		}
		err := content.CheckManifest(&manifest, func(i int) error {
			p := &manifest.Parts[i]
			if i < declared && p.Content.Kind == "blob" {
				return &Violation{Kind: content.ErrUnsupported, Code: CodeBlobPartNotAllowed, Path: prefix(i) + "/content",
					Detail: fmt.Sprintf("Part %q is a Blob Part; a connector has no Blob to reference, so return binary Parts as attachments", p.Key)}
			}
			if err := content.CheckExtensions(ctx, validator, p.Extensions); err != nil {
				return withPrefix(err, prefix(i)+"/extensions")
			}
			return nil
		})
		if err != nil {
			issue := issueFrom(err)
			if issue.Path == "/manifest" {
				issue.Path = "/content"
			}
			return &issue
		}
	}
	if err := withPrefix(content.CheckExtensions(ctx, validator, item.Extensions), "/extensions"); err != nil {
		issue := issueFrom(err)
		return &issue
	}
	return nil
}

// hasCompanion reports whether an item carries a companion attachment.
func hasCompanion(attachments []ConnectorAttachment) bool {
	for _, at := range attachments {
		if at.Role == content.CompanionRole {
			return true
		}
	}
	return false
}

func attachmentSizeIssue(attachments []ConnectorAttachment, limit int64) *Issue {
	for i := range attachments {
		at := &attachments[i]
		if at.SHA256 != "" && at.SizeBytes != nil && *at.SizeBytes > limit {
			return &Issue{Code: CodeAttachmentTooLarge, Path: "/attachments/" + strconv.Itoa(i) + "/size_bytes",
				Message: fmt.Sprintf("attachment %q is %d bytes; attachments.max_bytes allows %d, so leave it out of the item", at.Key, *at.SizeBytes, limit)}
		}
	}
	return nil
}

// AttachmentAnswer is a decoded valid describe_attachment response.
type AttachmentAnswer struct {
	SizeBytes      int64              `json:"size_bytes,omitempty"`
	SHA256         string             `json:"sha256,omitempty"`
	Skip           string             `json:"skip,omitempty"`
	ItemExtensions content.Extensions `json:"item_extensions,omitempty"`
}

// CheckAttachmentAnswer judges a 200 describe_attachment response exactly as
// the engine does before it issues an upload grant: the response schema, the
// effective attachments.max_bytes, and item_extensions only in namespaces
// and schema versions the manifest declares.
func CheckAttachmentAnswer(ctx context.Context, raw []byte, m *Manifest) []Issue {
	if len(raw) > EngineMaxResponseBytes {
		return []Issue{{Code: CodeResponseTooLarge, Message: fmt.Sprintf("the response is %d bytes; the limit is %d", len(raw), EngineMaxResponseBytes)}}
	}
	answer, ok := decodeAttachmentAnswerStrict(raw)
	if !ok {
		if issues := ValidateDocument("connector-describe-attachment-response.schema.json", raw); len(issues) > 0 {
			return issues
		}
		answer = AttachmentAnswer{}
		if err := json.Unmarshal(raw, &answer); err != nil {
			return []Issue{{Code: CodeSchema, Message: err.Error()}}
		}
	}
	if limit := AttachmentMaxBytes(m); answer.Skip == "" && answer.SizeBytes > limit {
		return []Issue{{Code: CodeAttachmentTooLarge, Path: "/size_bytes",
			Message: fmt.Sprintf("the attachment is %d bytes; attachments.max_bytes allows %d, so answer {\"skip\": \"too_large\"}", answer.SizeBytes, limit)}}
	}
	if err := withPrefix(content.CheckExtensions(ctx, newDeclaredExtensions(m), answer.ItemExtensions), "/item_extensions"); err != nil {
		return []Issue{issueFrom(err)}
	}
	return nil
}

// CheckUploadAnswer judges a 200 upload_attachment response.
func CheckUploadAnswer(raw []byte) []Issue {
	return ValidateDocument("connector-upload-attachment-response.schema.json", raw)
}

// CheckCredentialOutput judges a 200 check_credential response.
func CheckCredentialOutput(raw []byte) []Issue {
	return ValidateDocument("connector-check-credential-response.schema.json", raw)
}

// ConnectorErrorIssues judges a connector error envelope: a connector error
// carries a class, and retryable agrees with it (transient is retryable;
// access and source are terminal). The core maps the class to Connector
// Health, so a missing or contradictory class cannot be interpreted.
func ConnectorErrorIssues(class string, retryable bool) []Issue {
	switch class {
	case "":
		return []Issue{{Code: CodeWrongErrorClass, Path: "/error_class",
			Message: "a connector error envelope carries error_class access, transient or source, which the core maps to Connector Health"}}
	case ClassTransient:
		if !retryable {
			return []Issue{{Code: CodeWrongErrorClass, Path: "/retryable", Message: "class transient is retryable: answer retryable true"}}
		}
	case ClassAccess, ClassSource:
		if retryable {
			return []Issue{{Code: CodeWrongErrorClass, Path: "/retryable", Message: fmt.Sprintf("class %s is terminal until the source or the operator changes something: answer retryable false", class)}}
		}
	}
	return nil
}

// ValidateConnectorInstance validates a Connector Instance configuration and
// credential (JSON objects, the credential possibly null) against the schemas
// the manifest declares for kind, as the core does before it invokes the
// plugin. Issue paths start with /connector/config or /credential.
func ValidateConnectorInstance(m *Manifest, kind string, config, credential []byte) []Issue {
	var c *Connector
	if m != nil {
		c = m.Contributions.Connector
	}
	if c == nil {
		return []Issue{{Code: CodeInvalidManifest, Path: "/contributions/connector", Message: "the manifest declares no connector Contribution"}}
	}
	declared, ok := c.Kinds[kind]
	if !ok {
		return []Issue{{Code: CodeUnknownKind, Path: "/connector/kind", Message: fmt.Sprintf("kind %q is not declared under contributions.connector.kinds", kind)}}
	}
	issues := validateObject("connector/config", CodeInvalidConfig, config, declared.ConfigSchema)
	nullCredential := len(credential) == 0 || string(credential) == "null"
	switch {
	case declared.CredentialSchema == nil && !nullCredential:
		issues = append(issues, Issue{Code: CodeInvalidCredential, Path: "/credential", Message: fmt.Sprintf("kind %q takes no credential; send null", kind)})
	case declared.NeedsCredential() && nullCredential:
		issues = append(issues, Issue{Code: CodeInvalidCredential, Path: "/credential", Message: fmt.Sprintf("kind %q needs a credential", kind)})
	case declared.CredentialSchema != nil && !nullCredential:
		issues = append(issues, validateObject("credential", CodeInvalidCredential, credential, declared.CredentialSchema)...)
	}
	return issues
}

// ValidateConnectorAPIBody checks a parsed route delivery against its declared
// request schema. A nil schema accepts any JSON value; external references are
// forbidden, as for other plugin-declared schemas. Issue paths start at /body.
func ValidateConnectorAPIBody(requestSchema, body []byte) []Issue {
	instance, err := decodeInstance(body)
	if err == nil && len(requestSchema) > 0 {
		// The compiled schema, or its decode or compile error, is cached by
		// the SHA-256 of the raw schema bytes (bounded, shared with
		// configuration schemas, which compile the same way).
		var schema *jsonschema.Schema
		if schema, err = compiledConfigSchemaFor(requestSchema); err == nil {
			err = schema.Validate(instance)
		}
	}
	if err != nil {
		return []Issue{{Code: CodeInvalidConfig, Path: "/body", Message: err.Error()}}
	}
	return nil
}

// SameJSON reports whether two JSON documents are equal values; empty is null.
func SameJSON(a, b json.RawMessage) bool {
	// Identical bytes of a document that decodes into a generic value and
	// re-encodes deterministically (compactLenFast proves both) are equal.
	if bytes.Equal(a, b) {
		if len(a) == 0 {
			return true
		}
		if _, ok := compactLenFast(a); ok {
			return true
		}
	}
	var av, bv any
	if len(a) > 0 && json.Unmarshal(a, &av) != nil {
		return false
	}
	if len(b) > 0 && json.Unmarshal(b, &bv) != nil {
		return false
	}
	ab, _ := json.Marshal(av)
	bb, _ := json.Marshal(bv)
	return string(ab) == string(bb)
}

// compactLen is the length of raw decoded into a generic value and encoded
// again with json.Marshal, or len(raw) when it does not decode.
func compactLen(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	if n, ok := compactLenFast(raw); ok {
		return n
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return len(raw)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return len(raw)
	}
	return len(b)
}

// MinSecretLength is the shortest credential string looked for in plugin
// answers and output: shorter strings (a region, a flag) are not secrets and
// would match by chance.
const MinSecretLength = 8

// CredentialSecrets lists the string leaves of a credential JSON document of
// at least MinSecretLength characters.
func CredentialSecrets(credential json.RawMessage) []string {
	var v any
	if len(credential) == 0 || json.Unmarshal(credential, &v) != nil {
		return nil
	}
	seen := map[string]bool{}
	collectSecrets(v, seen)
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	return out
}

// ContainsSecret reports whether body holds one of the secrets, raw or JSON
// escaped. An empty string is in every body and holds no secret.
func ContainsSecret(body []byte, secrets []string) bool {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if bytes.Contains(body, stringBytes(secret)) {
			return true
		}
		// A secret without a byte json.Marshal escapes is its own escaped
		// form, already looked for.
		if needsJSONEscape(secret) {
			if escaped := jsonEscaped(secret); string(escaped) != secret && bytes.Contains(body, escaped) {
				return true
			}
		}
	}
	return false
}

func collectSecrets(v any, into map[string]bool) {
	switch v := v.(type) {
	case string:
		if len(v) >= MinSecretLength {
			into[v] = true
		}
	case map[string]any:
		for _, e := range v {
			collectSecrets(e, into)
		}
	case []any:
		for _, e := range v {
			collectSecrets(e, into)
		}
	}
}

func jsonEscaped(s string) []byte {
	b, _ := json.Marshal(s)
	return bytes.Trim(b, `"`)
}

// needsJSONEscape reports whether json.Marshal might write s other than as
// its own bytes: a control character, a quote, a backslash, an HTML
// character or any non-ASCII byte (U+2028, U+2029 and invalid UTF-8 are
// escaped or replaced). False guarantees jsonEscaped(s) == s.
func needsJSONEscape(s string) bool {
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c < 0x20, c >= utf8.RuneSelf, c == '"', c == '\\', c == '<', c == '>', c == '&':
			return true
		}
	}
	return false
}

// stringBytes views s as bytes without copying; the bytes are only read.
func stringBytes(s string) []byte {
	return unsafe.Slice(unsafe.StringData(s), len(s))
}

// The strict pass below decodes a connector answer in one scan of its bytes
// while enforcing its response schema. It accepts only documents it can
// prove that the schema accepts and that json.Unmarshal decodes into the
// same values: exact member names, each member at most once, strings of
// valid UTF-8 without lone surrogates, integers written as plain digits.
// Anything else, valid or not, reports false and takes the canonical
// ValidateDocument path, so every issue keeps its code, path and message.

// maxStrictDepth bounds the nesting the strict pass follows.
const maxStrictDepth = 128

type strictScanner struct {
	b []byte
	i int
}

func (s *strictScanner) ws() {
	for s.i < len(s.b) {
		switch s.b[s.i] {
		case ' ', '\t', '\n', '\r':
			s.i++
		default:
			return
		}
	}
}

// eat consumes c after optional whitespace.
func (s *strictScanner) eat(c byte) bool {
	s.ws()
	if s.i < len(s.b) && s.b[s.i] == c {
		s.i++
		return true
	}
	return false
}

func (s *strictScanner) peek() byte {
	s.ws()
	if s.i < len(s.b) {
		return s.b[s.i]
	}
	return 0
}

// end reports whether only whitespace is left.
func (s *strictScanner) end() bool {
	s.ws()
	return s.i == len(s.b)
}

// members scans an object, calling member with each name once the colon is
// consumed; member scans the value.
func (s *strictScanner) members(member func(name []byte) bool) bool {
	if !s.eat('{') {
		return false
	}
	if s.eat('}') {
		return true
	}
	for {
		name, ok := s.str()
		if !ok || !s.eat(':') || !member(name) {
			return false
		}
		if s.eat(',') {
			continue
		}
		return s.eat('}')
	}
}

// elements scans an array, calling element for each value, and returns the
// number of elements.
func (s *strictScanner) elements(element func() bool) (int, bool) {
	if !s.eat('[') {
		return 0, false
	}
	if s.eat(']') {
		return 0, true
	}
	for n := 1; ; n++ {
		if !element() {
			return n, false
		}
		if s.eat(',') {
			continue
		}
		return n, s.eat(']')
	}
}

// str scans a string and returns its decoded bytes, which alias the input
// when the string holds no escape.
func (s *strictScanner) str() ([]byte, bool) {
	if !s.eat('"') {
		return nil, false
	}
	start := s.i
	for s.i < len(s.b) {
		c := s.b[s.i]
		switch {
		case c == '"':
			s.i++
			return s.b[start : s.i-1], true
		case c == '\\':
			return s.escapedStr(start)
		case c < 0x20:
			return nil, false
		case c < utf8.RuneSelf:
			s.i++
		default:
			r, size := utf8.DecodeRune(s.b[s.i:])
			if r == utf8.RuneError && size <= 1 {
				return nil, false
			}
			s.i += size
		}
	}
	return nil, false
}

func (s *strictScanner) escapedStr(start int) ([]byte, bool) {
	out := make([]byte, s.i-start, s.i-start+16)
	copy(out, s.b[start:s.i])
	for s.i < len(s.b) {
		c := s.b[s.i]
		switch {
		case c == '"':
			s.i++
			return out, true
		case c == '\\':
			if s.i+1 >= len(s.b) {
				return nil, false
			}
			e := s.b[s.i+1]
			s.i += 2
			switch e {
			case '"', '\\', '/':
				out = append(out, e)
			case 'b':
				out = append(out, '\b')
			case 'f':
				out = append(out, '\f')
			case 'n':
				out = append(out, '\n')
			case 'r':
				out = append(out, '\r')
			case 't':
				out = append(out, '\t')
			case 'u':
				r, ok := s.hex4()
				if !ok {
					return nil, false
				}
				if r >= 0xD800 && r <= 0xDFFF {
					// Only a high surrogate followed by a low one; json.Unmarshal
					// replaces a lone surrogate.
					if r >= 0xDC00 || s.i+1 >= len(s.b) || s.b[s.i] != '\\' || s.b[s.i+1] != 'u' {
						return nil, false
					}
					s.i += 2
					low, ok := s.hex4()
					if !ok || low < 0xDC00 || low > 0xDFFF {
						return nil, false
					}
					r = 0x10000 + (r-0xD800)<<10 + (low - 0xDC00)
				}
				out = utf8.AppendRune(out, r)
			default:
				return nil, false
			}
		case c < 0x20:
			return nil, false
		case c < utf8.RuneSelf:
			out = append(out, c)
			s.i++
		default:
			r, size := utf8.DecodeRune(s.b[s.i:])
			if r == utf8.RuneError && size <= 1 {
				return nil, false
			}
			out = append(out, s.b[s.i:s.i+size]...)
			s.i += size
		}
	}
	return nil, false
}

func (s *strictScanner) hex4() (rune, bool) {
	if s.i+4 > len(s.b) {
		return 0, false
	}
	var r rune
	for _, c := range s.b[s.i : s.i+4] {
		switch {
		case c >= '0' && c <= '9':
			r = r<<4 | rune(c-'0')
		case c >= 'a' && c <= 'f':
			r = r<<4 | rune(c-'a'+10)
		case c >= 'A' && c <= 'F':
			r = r<<4 | rune(c-'A'+10)
		default:
			return 0, false
		}
	}
	s.i += 4
	return r, true
}

// boundedStr scans a string of minLen to maxLen characters (code points, as
// the schema counts them).
func (s *strictScanner) boundedStr(minLen, maxLen int) (string, bool) {
	v, ok := s.str()
	if !ok || len(v) < minLen || (len(v) > maxLen && utf8.RuneCount(v) > maxLen) {
		return "", false
	}
	return string(v), true
}

// uint scans a non-negative integer written as plain digits that fits an
// int64. A fraction or an exponent, which the schema may accept as an
// integer but json.Unmarshal refuses, takes the canonical path.
func (s *strictScanner) uint() (int64, bool) {
	s.ws()
	start := s.i
	var n int64
	for s.i < len(s.b) && s.b[s.i] >= '0' && s.b[s.i] <= '9' {
		d := int64(s.b[s.i] - '0')
		if n > (1<<63-1-d)/10 {
			return 0, false
		}
		n = n*10 + d
		s.i++
	}
	if s.i == start || (s.b[start] == '0' && s.i-start > 1) {
		return 0, false
	}
	if s.i < len(s.b) {
		switch s.b[s.i] {
		case '.', 'e', 'E':
			return 0, false
		}
	}
	return n, true
}

func (s *strictScanner) literal(word string) bool {
	if len(s.b)-s.i >= len(word) && string(s.b[s.i:s.i+len(word)]) == word {
		s.i += len(word)
		return true
	}
	return false
}

func (s *strictScanner) boolean() (bool, bool) {
	switch s.peek() {
	case 't':
		return true, s.literal("true")
	case 'f':
		return false, s.literal("false")
	}
	return false, false
}

// number scans a JSON number and returns its text.
func (s *strictScanner) number() ([]byte, bool) {
	s.ws()
	start := s.i
	digits := func() bool {
		from := s.i
		for s.i < len(s.b) && s.b[s.i] >= '0' && s.b[s.i] <= '9' {
			s.i++
		}
		return s.i > from
	}
	if s.i < len(s.b) && s.b[s.i] == '-' {
		s.i++
	}
	switch {
	case s.i < len(s.b) && s.b[s.i] == '0':
		s.i++
	case !digits():
		return nil, false
	}
	if s.i < len(s.b) && s.b[s.i] == '.' {
		s.i++
		if !digits() {
			return nil, false
		}
	}
	if s.i < len(s.b) && (s.b[s.i] == 'e' || s.b[s.i] == 'E') {
		s.i++
		if s.i < len(s.b) && (s.b[s.i] == '+' || s.b[s.i] == '-') {
			s.i++
		}
		if !digits() {
			return nil, false
		}
	}
	return s.b[start:s.i], true
}

// skip scans any JSON value.
func (s *strictScanner) skip(depth int) bool {
	if depth > maxStrictDepth {
		return false
	}
	switch s.peek() {
	case '{':
		return s.members(func([]byte) bool { return s.skip(depth + 1) })
	case '[':
		_, ok := s.elements(func() bool { return s.skip(depth + 1) })
		return ok
	case '"':
		_, ok := s.str()
		return ok
	case 't':
		return s.literal("true")
	case 'f':
		return s.literal("false")
	case 'n':
		return s.literal("null")
	}
	_, ok := s.number()
	return ok
}

// rawValue scans any JSON value and returns its bytes, as json.RawMessage
// holds them.
func (s *strictScanner) rawValue() (json.RawMessage, bool) {
	s.ws()
	start := s.i
	if !s.skip(0) {
		return nil, false
	}
	return json.RawMessage(s.b[start:s.i]), true
}

// value decodes any JSON value as json.Unmarshal does into an any.
func (s *strictScanner) value(depth int) (any, bool) {
	if depth > maxStrictDepth {
		return nil, false
	}
	switch s.peek() {
	case '{':
		object := map[string]any{}
		ok := s.members(func(name []byte) bool {
			if _, dup := object[string(name)]; dup {
				return false
			}
			v, ok := s.value(depth + 1)
			object[string(name)] = v
			return ok
		})
		return object, ok
	case '[':
		array := []any{}
		_, ok := s.elements(func() bool {
			v, ok := s.value(depth + 1)
			array = append(array, v)
			return ok
		})
		return array, ok
	case '"':
		v, ok := s.str()
		return string(v), ok
	case 't':
		return true, s.literal("true")
	case 'f':
		return false, s.literal("false")
	case 'n':
		return nil, s.literal("null")
	}
	text, ok := s.number()
	if !ok {
		return nil, false
	}
	f, err := strconv.ParseFloat(unsafe.String(unsafe.SliceData(text), len(text)), 64)
	return f, err == nil
}

// extensions decodes the shared Extensions schema: namespaces mapping to
// exactly a non-empty schema_version and a data object.
func (s *strictScanner) extensions() (content.Extensions, bool) {
	exts := content.Extensions{}
	ok := s.members(func(namespace []byte) bool {
		if _, dup := exts[string(namespace)]; dup {
			return false
		}
		var ext content.Extension
		var seen uint8
		ok := s.members(func(name []byte) bool {
			switch string(name) {
			case "schema_version":
				if seen&1 != 0 {
					return false
				}
				seen |= 1
				v, ok := s.boundedStr(1, 1<<31)
				ext.SchemaVersion = v
				return ok
			case "data":
				if seen&2 != 0 || s.peek() != '{' {
					return false
				}
				seen |= 2
				v, ok := s.value(1)
				ext.Data, _ = v.(map[string]any)
				return ok
			}
			return false
		})
		exts[string(namespace)] = ext
		return ok && seen == 3
	})
	return exts, ok
}

// textContent decodes the shared TextContent schema: exactly kind text and a
// non-empty text.
func (s *strictScanner) textContent() (content.Text, bool) {
	var text content.Text
	var seen uint8
	ok := s.members(func(name []byte) bool {
		switch string(name) {
		case "kind":
			if seen&1 != 0 {
				return false
			}
			seen |= 1
			v, ok := s.str()
			text.Kind = string(v)
			return ok && text.Kind == "text"
		case "text":
			if seen&2 != 0 {
				return false
			}
			seen |= 2
			v, ok := s.boundedStr(1, 1<<31)
			text.Text = v
			return ok
		}
		return false
	})
	return text, ok && seen == 3
}

// itemContent decodes an item's content: TextContent, or a connector
// Manifest without relations whose Parts carry text (a Blob Part, which the
// item check refuses, takes the canonical path).
func (s *strictScanner) itemContent() (*decodedContent, bool) {
	var kind, text []byte
	var parts []content.Part
	var seen uint8
	ok := s.members(func(name []byte) bool {
		var ok bool
		switch string(name) {
		case "kind":
			if seen&1 != 0 {
				return false
			}
			seen |= 1
			kind, ok = s.str()
		case "text":
			if seen&2 != 0 {
				return false
			}
			seen |= 2
			text, ok = s.str()
		case "parts":
			if seen&4 != 0 {
				return false
			}
			seen |= 4
			parts, ok = s.parts()
		}
		return ok
	})
	if !ok {
		return nil, false
	}
	switch string(kind) {
	case "text":
		if seen != 1|2 || len(text) == 0 {
			return nil, false
		}
		return &decodedContent{text: content.Text{Kind: "text", Text: string(text)}}, true
	case "manifest":
		if seen&2 != 0 {
			return nil, false
		}
		return &decodedContent{text: content.Text{Kind: "manifest"}, manifest: content.Manifest{Kind: "manifest", Parts: parts}}, true
	}
	return nil, false
}

func (s *strictScanner) parts() ([]content.Part, bool) {
	parts := []content.Part{}
	_, ok := s.elements(func() bool {
		var part content.Part
		var seen uint8
		ok := s.members(func(name []byte) bool {
			var bit uint8
			var ok bool
			switch string(name) {
			case "key":
				bit = 1
				part.Key, ok = s.boundedStr(1, 1<<31)
			case "role":
				bit = 2
				part.Role, ok = s.boundedStr(1, 1<<31)
			case "content":
				bit = 4
				part.Content, ok = s.textContent()
			case "parent_key":
				bit = 8
				part.ParentKey, ok = s.boundedStr(1, 1<<31)
			case "extensions":
				bit = 16
				part.Extensions, ok = s.extensions()
			}
			if seen&bit != 0 {
				return false
			}
			seen |= bit
			return ok
		})
		parts = append(parts, part)
		return ok && seen&7 == 7
	})
	return parts, ok
}

func (s *strictScanner) attachments() ([]ConnectorAttachment, bool) {
	attachments := []ConnectorAttachment{}
	n, ok := s.elements(func() bool {
		var at ConnectorAttachment
		var seen uint8
		ok := s.members(func(name []byte) bool {
			var bit uint8
			var ok bool
			switch string(name) {
			case "key":
				bit = 1
				at.Key, ok = s.boundedStr(1, 256)
			case "role":
				bit = 2
				at.Role, ok = s.boundedStr(1, 64)
			case "media_type":
				bit = 4
				at.MediaType, ok = s.boundedStr(0, 255)
				ok = ok && validMediaType(at.MediaType)
			case "ref":
				bit = 8
				at.Ref, ok = s.boundedStr(1, 1024)
			case "parent_key":
				bit = 16
				at.ParentKey, ok = s.boundedStr(1, 256)
			case "size_bytes":
				bit = 32
				var n int64
				n, ok = s.uint()
				at.SizeBytes = &n
			case "sha256":
				bit = 64
				at.SHA256, ok = s.boundedStr(64, 64)
				ok = ok && validSHA256(at.SHA256)
			case "extensions":
				bit = 128
				at.Extensions, ok = s.extensions()
			}
			if seen&bit != 0 {
				return false
			}
			seen |= bit
			return ok
		})
		attachments = append(attachments, at)
		// Required key, role, media_type and ref; sha256 requires size_bytes.
		return ok && seen&15 == 15 && (seen&64 == 0 || seen&32 != 0)
	})
	return attachments, ok && n <= 64
}

func (s *strictScanner) item() (ConnectorItem, *decodedContent, bool) {
	var item ConnectorItem
	var decoded *decodedContent
	var seen uint8
	ok := s.members(func(name []byte) bool {
		var bit uint8
		var ok bool
		switch string(name) {
		case "record_key":
			bit = 1
			item.RecordKey, ok = s.boundedStr(1, 1024)
		case "revision":
			bit = 2
			item.Revision, ok = s.boundedStr(1, 256)
		case "source_position":
			bit = 4
			item.SourcePosition, ok = s.boundedStr(1, 256)
		case "content":
			bit = 8
			s.ws()
			start := s.i
			decoded, ok = s.itemContent()
			item.Content = json.RawMessage(s.b[start:s.i])
		case "extensions":
			bit = 16
			item.Extensions, ok = s.extensions()
		case "withdraw":
			bit = 32
			item.Withdraw, ok = s.boolean()
		case "attachments":
			bit = 64
			item.Attachments, ok = s.attachments()
		}
		if seen&bit != 0 {
			return false
		}
		seen |= bit
		return ok
	})
	return item, decoded, ok && seen&1 != 0
}

func (s *strictScanner) pushStatus() (*ConnectorPushStatus, bool) {
	var push ConnectorPushStatus
	var seen uint8
	ok := s.members(func(name []byte) bool {
		var bit uint8
		var ok bool
		switch string(name) {
		case "state":
			bit = 1
			push.State, ok = s.boundedStr(0, 1<<31)
			ok = ok && (push.State == PushActive || push.State == PushPending || push.State == PushFailed)
		case "error_class":
			bit = 2
			push.ErrorClass, ok = s.boundedStr(0, 1<<31)
			ok = ok && (push.ErrorClass == ClassAccess || push.ErrorClass == ClassTransient || push.ErrorClass == ClassSource)
		case "code":
			bit = 4
			push.Code, ok = s.boundedStr(0, 1<<31)
			ok = ok && validLowerIdent(push.Code)
		case "poll_interval_seconds":
			bit = 8
			var n int64
			n, ok = s.uint()
			ok = ok && n >= 60 && n <= 86400
			push.PollIntervalSeconds = int(n)
		}
		if seen&bit != 0 {
			return false
		}
		seen |= bit
		return ok
	})
	return &push, ok && seen&1 != 0
}

// decodeFetchPageStrict decodes a fetch response that
// connector-fetch-response.schema.json accepts, with each item's decoded
// content, or reports false.
func decodeFetchPageStrict(raw []byte) (ConnectorPage, []*decodedContent, bool) {
	const (
		fieldItems = 1 << iota
		fieldCheckpoint
		fieldMore
		fieldReads
		fieldDiagnostics
		fieldNotice
		fieldNotDue
		fieldPush
		fieldConcurrency
		fieldRepeated
		required = fieldItems | fieldCheckpoint | fieldMore
	)
	s := strictScanner{b: raw}
	var page ConnectorPage
	var contents []*decodedContent
	var seen uint16
	ok := s.members(func(name []byte) bool {
		var bit uint16
		var ok bool
		switch string(name) {
		case "items":
			bit = fieldItems
			page.Items = []ConnectorItem{}
			var n int
			n, ok = s.elements(func() bool {
				item, decoded, ok := s.item()
				page.Items = append(page.Items, item)
				contents = append(contents, decoded)
				return ok
			})
			ok = ok && n <= 1000
		case "checkpoint":
			bit = fieldCheckpoint
			page.Checkpoint, ok = s.rawValue()
		case "more":
			bit = fieldMore
			page.More, ok = s.boolean()
		case "reads":
			bit = fieldReads
			page.Reads, ok = s.uint()
		case "diagnostics":
			bit = fieldDiagnostics
			if s.peek() == '{' {
				page.Diagnostics, ok = s.rawValue()
			}
		case "notice":
			bit = fieldNotice
			page.Notice, ok = s.boundedStr(0, 1<<31)
			ok = ok && validLowerIdent(page.Notice)
		case "not_due":
			bit = fieldNotDue
			page.NotDue, ok = s.boolean()
		case "push":
			bit = fieldPush
			page.Push, ok = s.pushStatus()
		case "submission_concurrency":
			bit = fieldConcurrency
			var n int64
			n, ok = s.uint()
			ok = ok && n >= 1 && n <= 32
			page.SubmissionConcurrency = int(n)
		case "allow_repeated_record_keys":
			bit = fieldRepeated
			var v bool
			v, ok = s.boolean()
			page.AllowRepeatedRecordKeys = &v
		}
		if seen&bit != 0 {
			return false
		}
		seen |= bit
		return ok
	})
	if !ok || !s.end() || seen&required != required {
		return ConnectorPage{}, nil, false
	}
	return page, contents, true
}

// decodeAttachmentAnswerStrict decodes a describe_attachment response that
// connector-describe-attachment-response.schema.json accepts, or reports
// false.
func decodeAttachmentAnswerStrict(raw []byte) (AttachmentAnswer, bool) {
	const (
		fieldSize = 1 << iota
		fieldSHA256
		fieldSkip
		fieldExtensions
	)
	s := strictScanner{b: raw}
	var answer AttachmentAnswer
	var seen uint8
	ok := s.members(func(name []byte) bool {
		var bit uint8
		var ok bool
		switch string(name) {
		case "size_bytes":
			bit = fieldSize
			answer.SizeBytes, ok = s.uint()
			ok = ok && answer.SizeBytes >= 1
		case "sha256":
			bit = fieldSHA256
			answer.SHA256, ok = s.boundedStr(64, 64)
			ok = ok && validSHA256(answer.SHA256)
		case "skip":
			bit = fieldSkip
			answer.Skip, ok = s.boundedStr(0, 1<<31)
			ok = ok && validLowerIdent(answer.Skip)
		case "item_extensions":
			bit = fieldExtensions
			answer.ItemExtensions, ok = s.extensions()
		}
		if seen&bit != 0 {
			return false
		}
		seen |= bit
		return ok
	})
	// oneOf: an exact size and sha256 alone, or a skip with optional
	// item_extensions.
	exact := seen == fieldSize|fieldSHA256
	skip := seen&fieldSkip != 0 && seen&(fieldSize|fieldSHA256) == 0
	if !ok || !s.end() || !(exact || skip) {
		return AttachmentAnswer{}, false
	}
	return answer, true
}

// validLowerIdent matches ^[a-z][a-z0-9_]*$ with at most 64 characters.
func validLowerIdent(v string) bool {
	if len(v) == 0 || len(v) > 64 || v[0] < 'a' || v[0] > 'z' {
		return false
	}
	for i := 1; i < len(v); i++ {
		if c := v[i]; (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

// validSHA256 matches ^[0-9a-f]{64}$.
func validSHA256(v string) bool {
	if len(v) != 64 {
		return false
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// validMediaType matches
// ^[a-z0-9][a-z0-9!#$&^_.+-]*/[a-z0-9][a-z0-9!#$&^_.+-]*$.
func validMediaType(v string) bool {
	slash := -1
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c == '/':
			if slash >= 0 {
				return false
			}
			slash = i
			continue
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			continue
		}
		// A symbol never starts the type or the subtype.
		if i == 0 || i == slash+1 {
			return false
		}
		switch c {
		case '!', '#', '$', '&', '^', '_', '.', '+', '-':
		default:
			return false
		}
	}
	return slash > 0 && slash < len(v)-1
}

// compactLenFast returns compactLen(raw) in one scan for a document that
// decodes into a generic value and encodes again as the same bytes without
// whitespace: strings without escapes or bytes json.Marshal escapes,
// integers of at most 15 digits (exact as float64), no repeated member.
// Anything else reports false.
func compactLenFast(raw []byte) (int, bool) {
	c := compactScanner{strictScanner: strictScanner{b: raw}}
	if !c.value(0) || !c.end() {
		return 0, false
	}
	return c.n, true
}

type compactScanner struct {
	strictScanner
	n int
}

func (c *compactScanner) value(depth int) bool {
	if depth > maxStrictDepth {
		return false
	}
	switch c.peek() {
	case '{':
		c.i++
		c.n++
		if c.eat('}') {
			c.n++
			return true
		}
		var small [16][]byte
		names := small[:0]
		var many map[string]struct{}
		for {
			name, ok := c.plainString()
			if !ok {
				return false
			}
			if many != nil {
				if _, dup := many[string(name)]; dup {
					return false
				}
				many[string(name)] = struct{}{}
			} else {
				for _, seen := range names {
					if bytes.Equal(seen, name) {
						return false
					}
				}
				names = append(names, name)
				if len(names) == len(small) {
					many = make(map[string]struct{}, 2*len(small))
					for _, seen := range names {
						many[string(seen)] = struct{}{}
					}
				}
			}
			if !c.eat(':') || !c.value(depth+1) {
				return false
			}
			c.n++ // the colon
			if c.eat(',') {
				c.n++
				continue
			}
			c.n++
			return c.eat('}')
		}
	case '[':
		c.i++
		c.n++
		if c.eat(']') {
			c.n++
			return true
		}
		for {
			if !c.value(depth + 1) {
				return false
			}
			if c.eat(',') {
				c.n++
				continue
			}
			c.n++
			return c.eat(']')
		}
	case '"':
		_, ok := c.plainString()
		return ok
	case 't':
		c.n += 4
		return c.literal("true")
	case 'f':
		c.n += 5
		return c.literal("false")
	case 'n':
		c.n += 4
		return c.literal("null")
	}
	return c.shortInteger()
}

// plainString scans a string that json.Marshal writes back byte for byte
// and returns its contents.
func (c *compactScanner) plainString() ([]byte, bool) {
	if !c.eat('"') {
		return nil, false
	}
	start := c.i
	for c.i < len(c.b) {
		b := c.b[c.i]
		switch {
		case b == '"':
			c.i++
			c.n += c.i - start + 1
			return c.b[start : c.i-1], true
		case b < 0x20, b == '\\', b == '<', b == '>', b == '&':
			return nil, false
		case b < utf8.RuneSelf:
			c.i++
		default:
			r, size := utf8.DecodeRune(c.b[c.i:])
			if (r == utf8.RuneError && size <= 1) || r == '\u2028' || r == '\u2029' {
				return nil, false
			}
			c.i += size
		}
	}
	return nil, false
}

// shortInteger scans an integer of at most 15 digits, which a float64
// holds exactly and json.Marshal writes back as the same digits.
func (c *compactScanner) shortInteger() bool {
	start := c.i
	if c.i < len(c.b) && c.b[c.i] == '-' {
		c.i++
	}
	from := c.i
	for c.i < len(c.b) && c.b[c.i] >= '0' && c.b[c.i] <= '9' {
		c.i++
	}
	digits := c.i - from
	if digits == 0 || digits > 15 || (c.b[from] == '0' && digits > 1) {
		return false
	}
	if c.i < len(c.b) {
		switch c.b[c.i] {
		case '.', 'e', 'E':
			return false
		}
	}
	c.n += c.i - start
	return true
}
