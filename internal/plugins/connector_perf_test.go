package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// The legacy* functions below are connector.go before the single-pass
// change, kept verbatim (renamed) as the parity reference.

func legacyConnCheckConnectorOutput(ctx context.Context, raw []byte, requestCheckpoint json.RawMessage, m *Manifest, api string) []Issue {
	if limit := ConnectorMaxResponseBytes(m); len(raw) > limit {
		return []Issue{{Code: CodeResponseTooLarge, Message: fmt.Sprintf("the response is %d bytes; the limit is %d (declared max_response_bytes, capped by the engine at %d)", len(raw), limit, EngineMaxResponseBytes)}}
	}
	if issues := ValidateDocument("connector-fetch-response.schema.json", raw); len(issues) > 0 {
		for index := range issues {
			if issues[index].Path == "/submission_concurrency" {
				issues[index].Message = "submission_concurrency must be an integer from 1 to 32; omit it for serial submission: " + issues[index].Message
			}
		}
		return issues
	}
	var page ConnectorPage
	if err := json.Unmarshal(raw, &page); err != nil {
		return []Issue{{Code: CodeSchema, Message: err.Error()}}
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
	if limit, n := ConnectorMaxCheckpointBytes(m), legacyConnCompactLen(page.Checkpoint); n > limit {
		issues = append(issues, Issue{Code: CodeCheckpointTooLarge, Path: "/checkpoint",
			Message: fmt.Sprintf("the checkpoint serializes to %d bytes; the limit is %d (declared max_checkpoint_bytes, at most %d)", n, limit, MaxDeclaredCheckpointBytes)})
	}
	if n := legacyConnCompactLen(page.Diagnostics); n > MaxDiagnosticsBytes {
		issues = append(issues, Issue{Code: CodeDiagnosticsTooLarge, Path: "/diagnostics",
			Message: fmt.Sprintf("diagnostics serialize to %d bytes; the core stores at most %d", n, MaxDiagnosticsBytes)})
	}
	if page.NotDue && (len(page.Items) > 0 || page.More || !legacyConnSameJSON(page.Checkpoint, requestCheckpoint)) {
		issues = append(issues, Issue{Code: CodeInvalidNotDue, Path: "/not_due",
			Message: "not_due: true skips the run: answer no items, more: false and the request's checkpoint unchanged"})
	}
	for index, item := range page.Items {
		var manifest content.Manifest
		if len(item.Attachments) > 0 && json.Unmarshal(item.Content, &manifest) == nil && manifest.Kind == "manifest" && len(manifest.Parts) == 0 && !ResolveAPI(api).Speaks(FeatureConnectorAttachmentOnly) {
			issues = append(issues, Issue{Code: CodeAttachmentOnlyUnsupported, Path: fmt.Sprintf("/items/%d/content/parts", index), Message: "attachment-only Manifests require Plugin API " + FeatureSince(FeatureConnectorAttachmentOnly)})
		}
		if hasCompanion(item.Attachments) && json.Unmarshal(item.Content, &manifest) == nil && manifest.Kind == "manifest" && len(manifest.Parts) == 0 && !ResolveAPI(api).Speaks(FeatureCompanionAttachments) {
			issues = append(issues, Issue{Code: CodeCompanionsUnsupported, Path: fmt.Sprintf("/items/%d/attachments", index), Message: "companion attachments beside a source attachment require Plugin API " + FeatureSince(FeatureCompanionAttachments)})
		}
	}
	issues = append(issues, pushStatusIssues(page.Push, m)...)
	return append(issues, legacyConnCheckItems(ctx, page.Items, m, ordered && page.AllowRepeatedRecordKeys != nil && *page.AllowRepeatedRecordKeys)...)
}
func legacyConnCheckItems(ctx context.Context, items []ConnectorItem, m *Manifest, allowRepeated bool) []Issue {
	var issues []Issue
	validator := newDeclaredExtensions(m)
	seen := map[string]int{}
	for i, item := range items {
		path := fmt.Sprintf("/items/%d", i)
		if first, dup := seen[item.RecordKey]; dup && !allowRepeated {
			issues = append(issues, Issue{Code: CodeDuplicateRecordKey, Path: path + "/record_key",
				Message: fmt.Sprintf("Record Key %q is also item %d of this page; return each item once per page", item.RecordKey, first)})
			continue
		}
		seen[item.RecordKey] = i
		if len(item.Attachments) > 0 && !item.Withdraw {
			if limit := AttachmentMaxBytes(m); limit == 0 {
				issues = append(issues, Issue{Code: CodeAttachmentsUnsupported, Path: path + "/attachments",
					Message: fmt.Sprintf("item %q carries attachments, which need contributions.connector.attachments in the manifest (Plugin API 0.4)", item.RecordKey)})
				continue
			} else if issue := legacyConnAttachmentSizeIssue(item.Attachments, limit); issue != nil {
				issue.Path = path + issue.Path
				issues = append(issues, *issue)
				continue
			}
		}
		if issue := legacyConnCheckConnectorItem(ctx, item, validator); issue != nil {
			issue.Path = path + issue.Path
			issues = append(issues, *issue)
		}
	}
	return issues
}
func legacyConnCheckConnectorItem(ctx context.Context, item ConnectorItem, validator *declaredExtensions) *Issue {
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
	if err := json.Unmarshal(item.Content, &text); err != nil {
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
		if err := json.Unmarshal(item.Content, &manifest); err != nil {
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
		for _, at := range item.Attachments {
			manifest.Parts = append(manifest.Parts, content.Part{Key: at.Key, ParentKey: at.ParentKey, Role: at.Role,
				Content: content.Text{Kind: "blob", BlobID: "attachment", MediaType: at.MediaType}, Extensions: at.Extensions})
		}
		err := content.CheckManifest(&manifest, func(i int) error {
			p := manifest.Parts[i]
			prefix := fmt.Sprintf("/content/parts/%d", i)
			if i >= declared {
				prefix = fmt.Sprintf("/attachments/%d", i-declared)
			} else if p.Content.Kind == "blob" {
				return &Violation{Kind: content.ErrUnsupported, Code: CodeBlobPartNotAllowed, Path: prefix + "/content",
					Detail: fmt.Sprintf("Part %q is a Blob Part; a connector has no Blob to reference, so return binary Parts as attachments", p.Key)}
			}
			return withPrefix(content.CheckExtensions(ctx, validator, p.Extensions), prefix+"/extensions")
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
func legacyConnAttachmentSizeIssue(attachments []ConnectorAttachment, limit int64) *Issue {
	for i, at := range attachments {
		if at.SHA256 != "" && at.SizeBytes != nil && *at.SizeBytes > limit {
			return &Issue{Code: CodeAttachmentTooLarge, Path: fmt.Sprintf("/attachments/%d/size_bytes", i),
				Message: fmt.Sprintf("attachment %q is %d bytes; attachments.max_bytes allows %d, so leave it out of the item", at.Key, *at.SizeBytes, limit)}
		}
	}
	return nil
}
func legacyConnCheckAttachmentAnswer(ctx context.Context, raw []byte, m *Manifest) []Issue {
	if len(raw) > EngineMaxResponseBytes {
		return []Issue{{Code: CodeResponseTooLarge, Message: fmt.Sprintf("the response is %d bytes; the limit is %d", len(raw), EngineMaxResponseBytes)}}
	}
	if issues := ValidateDocument("connector-describe-attachment-response.schema.json", raw); len(issues) > 0 {
		return issues
	}
	var answer AttachmentAnswer
	if err := json.Unmarshal(raw, &answer); err != nil {
		return []Issue{{Code: CodeSchema, Message: err.Error()}}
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
func legacyConnValidateConnectorAPIBody(requestSchema, body []byte) []Issue {
	instance, err := decodeInstance(body)
	if err == nil && len(requestSchema) > 0 {
		var value any
		value, err = decodeInstance(requestSchema)
		if err == nil {
			if schema, compileErr := compileUserSchema(value); compileErr != nil {
				err = compileErr
			} else {
				err = schema.Validate(instance)
			}
		}
	}
	if err != nil {
		return []Issue{{Code: CodeInvalidConfig, Path: "/body", Message: err.Error()}}
	}
	return nil
}
func legacyConnSameJSON(a, b json.RawMessage) bool {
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
func legacyConnCompactLen(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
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
func legacyConnContainsSecret(body []byte, secrets []string) bool {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if bytes.Contains(body, []byte(secret)) || bytes.Contains(body, jsonEscaped(secret)) {
			return true
		}
	}
	return false
}

const connPerfFixtures = "../../contracts/plugins/v0/fixtures"

type connPerfCase struct {
	File     string `json:"file"`
	Schema   string `json:"schema"`
	Request  string `json:"request"`
	Manifest string `json:"manifest"`
}

func connPerfIndex(t testing.TB) []connPerfCase {
	t.Helper()
	var index struct {
		Cases []connPerfCase `json:"cases"`
	}
	b, err := os.ReadFile(filepath.Join(connPerfFixtures, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &index); err != nil {
		t.Fatal(err)
	}
	return index.Cases
}

func connPerfRead(t testing.TB, file string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(connPerfFixtures, file))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// connPerfManifests are the connector manifest fixtures with their own
// Plugin API, so every capability gate is exercised both ways.
func connPerfManifests(t testing.TB) map[string]*Manifest {
	t.Helper()
	out := map[string]*Manifest{"none": nil}
	for _, name := range []string{"connector.yaml", "connector-attachments.yaml", "connector-companions.yaml",
		"connector-push.yaml", "connector-ordered-019.yaml", "connector-concurrency.yaml", "connector-scoped.yaml"} {
		report := Inspect(filepath.Join(connPerfFixtures, "manifests/valid", name))
		if report.Manifest == nil {
			t.Fatalf("%s: %+v", name, report.Errors)
		}
		out[name] = report.Manifest
	}
	return out
}

var connPerfAPIs = []string{"", "0.3.0", "0.4.0", "0.15.0", "0.19.0", "0.26.0", "9.0.0"}

// connSameIssues compares issue lists exactly; nil and empty are both "no
// issue".
func connSameIssues(t testing.TB, label string, got, want []Issue) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	got, want = connStableIssues(got), connStableIssues(want)
	if reflect.DeepEqual(got, want) {
		return
	}
	// ValidateDocument lists leaf issues in jsonschema's map order: only a
	// pure schema verdict may differ in order, never the engine's checks.
	schemaOnly := len(got) == len(want)
	for _, issue := range append(append([]Issue(nil), got...), want...) {
		schemaOnly = schemaOnly && issue.Code == CodeSchema
	}
	if schemaOnly {
		key := func(issues []Issue) []string {
			out := make([]string, len(issues))
			for i, issue := range issues {
				out[i] = issue.Path + "\x00" + issue.Message
			}
			sort.Strings(out)
			return out
		}
		if reflect.DeepEqual(key(got), key(want)) {
			return
		}
	}
	t.Fatalf("%s: issues differ\n got: %#v\nwant: %#v", label, got, want)
}

// connStableIssues sorts the property names jsonschema lists in map order
// in "additional properties ... not allowed" and drops the duplicates this
// exposes (leafIssues deduplicates before, on the unsorted message), so that
// two runs of the same canonical ValidateDocument path compare equal.
func connStableIssues(issues []Issue) []Issue {
	var out []Issue
	seen := map[Issue]bool{}
	for _, issue := range issues {
		const marker, suffix = "additional properties ", " not allowed"
		if at := strings.Index(issue.Message, marker); at >= 0 && strings.HasSuffix(issue.Message, suffix) {
			head := issue.Message[:at+len(marker)]
			names := strings.Split(strings.TrimSuffix(issue.Message[len(head):], suffix), ", ")
			sort.Strings(names)
			issue.Message = head + strings.Join(names, ", ") + suffix
		}
		if !seen[issue] {
			seen[issue] = true
			out = append(out, issue)
		}
	}
	return out
}

// connFetchBodies returns every fetch and receive response fixture plus
// handcrafted edge cases around what the strict pass accepts.
func connFetchBodies(t testing.TB) [][]byte {
	t.Helper()
	var bodies [][]byte
	for _, c := range connPerfIndex(t) {
		if strings.HasPrefix(c.Schema, "connector-") {
			bodies = append(bodies, connPerfRead(t, c.File))
		}
	}
	hex := strings.Repeat("ab", 32)
	for _, body := range []string{
		`{"items":[],"checkpoint":null,"more":false}`,
		` {"items":[],"checkpoint":{"a":1},"more":false} `,
		`{"items":[],"checkpoint":{"a":1},"more":false}x`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"more":false}`,
		`{"items":[],"checkpoint":{"a":1},"More":false}`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"reads":1.0}`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"reads":1e2}`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"reads":-1}`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"reads":99999999999999999999}`,
		`{"items":[],"checkpoint":{"a":1,"a":2},"more":false}`,
		`{"items":[],"checkpoint":1e400,"more":false}`,
		`{"items":[],"checkpoint":"<&>\u2028","more":false,"diagnostics":{"x":"\u00e9"}}`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"diagnostics":[]}`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"notice":"spend_cap"}`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"notice":"Spend"}`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"submission_concurrency":0}`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"submission_concurrency":32}`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"submission_concurrency":33}`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"allow_repeated_record_keys":true}`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"not_due":true}`,
		`{"items":[],"checkpoint":{"a" : 1},"more":false,"not_due":true}`,
		`{"items":[{"record_key":"a","withdraw":true}],"checkpoint":{"a":1},"more":false,"not_due":true}`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"push":{"state":"active","poll_interval_seconds":60}}`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"push":{"state":"failed","error_class":"access","code":"revoked"}}`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"push":{"state":"failed"}}`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"push":{"state":"active","poll_interval_seconds":59}}`,
		`{"items":[],"checkpoint":{"a":1},"more":false,"push":{"state":"sleeping"}}`,
		`{"items":[{"record_key":"a","content":{"kind":"text","text":"x"}},{"record_key":"a","content":{"kind":"text","text":"y"}}],"checkpoint":1,"more":true}`,
		`{"items":[{"record_key":"a","content":{"kind":"text","text":"x"}},{"record_key":"a","content":{"kind":"text","text":"y"}}],"checkpoint":1,"more":true,"allow_repeated_record_keys":true}`,
		`{"items":[{"record_key":"","content":{"kind":"text","text":"x"}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"text","text":""}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"text","text":"\u0000"}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"text","text":"\ud83d\ude00 \u00e9 \/ \b\f\n\r\t \"q\" \\"}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"text","text":"\ud83d"}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"text","text":"` + "\xff" + `"}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"text","text":"x","Text":"y"}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"text","text":"x","parts":[]}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"manifest"}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"manifest","parts":[]}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"manifest","parts":[],"relations":[]}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"manifest","parts":[{"key":"b","role":"body","content":{"kind":"blob","blob_id":"x","media_type":"text/plain"}}]}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"manifest","parts":[{"key":"b","role":"body","content":{"kind":"text","text":"x"}},{"key":"b","role":"body","content":{"kind":"text","text":"y"}}]}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"manifest","parts":[{"key":"b","parent_key":"z","role":"body","content":{"kind":"text","text":"x"}}]}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"manifest","parts":[{"key":"b","role":"body","content":{"kind":"text","text":"x"},"extensions":{"nope":{"schema_version":"1","data":{}}}}]}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"text","text":"x"},"extensions":{"example-mail":{"schema_version":"1","data":{"skipped":["a",1,1.5,true,null,{"k":[]}]}}}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"text","text":"x"},"extensions":{"example-mail":{"schema_version":"1","data":{"skipped":"no"}}}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"text","text":"x"},"extensions":{"example-mail":{"schema_version":"1","data":{"k":1,"k":2}}}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"text","text":"x"},"extensions":{"example-mail":{"schema_version":"1","data":{"k":1e400}}}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"text","text":"x"},"extensions":{"example-mail":{"schema_version":"","data":{}}}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"text","text":"x"},"extensions":{"quivr.metadata":{"schema_version":"1","data":{"title":"T"}}}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","withdraw":true,"content":{"kind":"text","text":"x"}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","withdraw":true,"extensions":{}}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a"}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":null}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"manifest","parts":[{"key":"b","role":"body","content":{"kind":"text","text":"x"}}]},"attachments":[{"key":"f","role":"attachment","media_type":"application/pdf","size_bytes":10,"sha256":"` + hex + `","ref":"r"}]}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"manifest","parts":[{"key":"b","role":"body","content":{"kind":"text","text":"x"}}]},"attachments":[{"key":"f","role":"attachment","media_type":"application/pdf","size_bytes":99999999,"sha256":"` + hex + `","ref":"r"}]}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"manifest","parts":[{"key":"b","role":"body","content":{"kind":"text","text":"x"}}]},"attachments":[{"key":"f","role":"attachment","media_type":"application/pdf","sha256":"` + hex + `","ref":"r"}]}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"manifest","parts":[{"key":"b","role":"body","content":{"kind":"text","text":"x"}}]},"attachments":[{"key":"f","role":"attachment","media_type":"Application/pdf","ref":"r"}]}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"manifest","parts":[{"key":"b","role":"body","content":{"kind":"text","text":"x"}}]},"attachments":[{"key":"f","role":"attachment","media_type":"a/b/c","ref":"r"}]}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"manifest","parts":[{"key":"b","role":"body","content":{"kind":"text","text":"x"}}]},"attachments":[{"key":"f","role":"attachment","media_type":"a+b/c.d-e","parent_key":"b","ref":"r","extensions":{"example-mail.attachment":{"schema_version":"1","data":{"name":"n"}}}}]}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"manifest","parts":[{"key":"b","role":"body","content":{"kind":"text","text":"x"}}]},"attachments":[{"key":"b","role":"attachment","media_type":"text/plain","ref":"r"}]}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"manifest","parts":[]},"attachments":[{"key":"s","role":"source","media_type":"text/plain","ref":"r"},{"key":"c","role":"companion","media_type":"text/plain","ref":"r2"}]}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"manifest"},"attachments":[{"key":"s","role":"source","media_type":"text/plain","ref":"r"}]}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"manifest","parts":[]},"attachments":[{"key":"s","role":"body","media_type":"text/plain","ref":"r"}]}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","content":{"kind":"text","text":"x"},"attachments":[{"key":"s","role":"source","media_type":"text/plain","ref":"r"}]}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","withdraw":true,"attachments":[{"key":"s","role":"source","media_type":"text/plain","ref":"r"}]}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"` + strings.Repeat("é", 1024) + `","withdraw":true}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"` + strings.Repeat("é", 1025) + `","withdraw":true}],"checkpoint":1,"more":false}`,
		`{"items":[{"record_key":"a","withdraw":true}],"checkpoint":"` + strings.Repeat("x", 70000) + `","more":false}`,
		`{"items":[{"record_key":"a","withdraw":true}],"checkpoint":{"d":` + strings.Repeat("[", 200) + strings.Repeat("]", 200) + `},"more":false}`,
		`{"items":[],"checkpoint":{},"more":false,"diagnostics":{"x":"` + strings.Repeat("y", 17000) + `"}}`,
		`[]`, `null`, ``, `{`, `{"items":[`, `{"items":[],"checkpoint":1,"more":tru}`,
		`{"items":[],"checkpoint":01,"more":false}`, `{"items":[],"checkpoint":1.,"more":false}`, `{"items":[],"checkpoint":-,"more":false}`,
		`{"items":[,],"checkpoint":1,"more":false}`, `{"items":[],"checkpoint":1,"more":false,}`, `{"items" [],"checkpoint":1,"more":false}`,
		`{"items":[],"checkpoint":"\x","more":false}`, `{"items":[],"checkpoint":"\u12","more":false}`,
		`{"items":[],"check\u0070oint":1,"more":false}`,
		`{"items":[{"content":{"1":"","0":[]}}]}`,
		`{"items":[{"record_key":"0","extensions":{"'":{"0":"","":{}}}}],"0":0,"":false}`,
	} {
		bodies = append(bodies, []byte(body))
	}
	return bodies
}

// TestCheckConnectorOutputSinglePassParity checks every fetch body, under
// every manifest and API, against the legacy implementation.
func TestCheckConnectorOutputSinglePassParity(t *testing.T) {
	ctx := context.Background()
	manifests := connPerfManifests(t)
	checkpoints := []json.RawMessage{nil, json.RawMessage(`null`), json.RawMessage(`{"a":1}`), json.RawMessage(`{"a": 1}`),
		json.RawMessage(`{"cursor":"2026-09-29T08:30:00Z"}`), json.RawMessage(`{"link":"delta-1"}`)}
	for i, body := range connFetchBodies(t) {
		for name, m := range manifests {
			for _, api := range connPerfAPIs {
				for _, cp := range checkpoints {
					got := CheckConnectorOutput(ctx, body, cp, m, api)
					want := legacyConnCheckConnectorOutput(ctx, body, cp, m, api)
					connSameIssues(t, fmt.Sprintf("body %d manifest %s api %q checkpoint %s", i, name, api, cp), got, want)
				}
			}
		}
	}
}

// TestStrictFetchDecodeIsSound checks that whatever the strict pass accepts
// the schema accepts and json.Unmarshal decodes into the same page and
// contents, and that valid fixtures do take the strict pass.
func TestStrictFetchDecodeIsSound(t *testing.T) {
	strict := 0
	for i, body := range connFetchBodies(t) {
		if connAssertStrictSound(t, fmt.Sprintf("body %d", i), body) {
			strict++
		}
	}
	for _, file := range []string{"responses/connector/valid.json", "responses/connector/attachments.json",
		"responses/connector/attachment-only-companion.json", "responses/connector/push-active.json",
		"responses/connector/ordered-revisions.json", "responses/connector/not-due.json"} {
		if _, _, ok := decodeFetchPageStrict(connPerfRead(t, file)); !ok {
			t.Errorf("%s: a valid page should take the strict pass", file)
		}
	}
	if _, _, ok := decodeFetchPageStrict(connPerfPage(100)); !ok {
		t.Error("the benchmark page should take the strict pass")
	}
	if strict < 20 {
		t.Fatalf("only %d bodies took the strict pass", strict)
	}
}

func connAssertStrictSound(t testing.TB, label string, body []byte) bool {
	t.Helper()
	page, contents, ok := decodeFetchPageStrict(body)
	if !ok {
		return false
	}
	if issues := ValidateDocument("connector-fetch-response.schema.json", body); len(issues) > 0 {
		t.Fatalf("%s: strict pass accepted a body the schema refuses: %+v\n%s", label, issues, body)
	}
	var want ConnectorPage
	if err := json.Unmarshal(body, &want); err != nil {
		t.Fatalf("%s: strict pass accepted a body json.Unmarshal refuses: %v", label, err)
	}
	if !reflect.DeepEqual(page, want) {
		t.Fatalf("%s: strict page differs\n got: %#v\nwant: %#v", label, page, want)
	}
	if len(contents) != len(page.Items) {
		t.Fatalf("%s: %d contents for %d items", label, len(contents), len(page.Items))
	}
	for i, item := range page.Items {
		if contents[i] == nil {
			if len(item.Content) != 0 {
				t.Fatalf("%s: item %d content not decoded", label, i)
			}
			continue
		}
		var text content.Text
		if err := json.Unmarshal(item.Content, &text); err != nil || !reflect.DeepEqual(text, contents[i].text) {
			t.Fatalf("%s: item %d text %#v, want %#v (%v)", label, i, contents[i].text, text, err)
		}
		if text.Kind == "manifest" {
			var manifest content.Manifest
			if err := json.Unmarshal(item.Content, &manifest); err != nil || !reflect.DeepEqual(manifest, contents[i].manifest) {
				t.Fatalf("%s: item %d manifest %#v, want %#v (%v)", label, i, contents[i].manifest, manifest, err)
			}
		}
	}
	return true
}

// connMutate rewrites a random node of a decoded JSON document.
func connMutate(rng *rand.Rand, v any, depth int) any {
	names := []string{"items", "checkpoint", "more", "reads", "diagnostics", "notice", "not_due", "push", "submission_concurrency",
		"allow_repeated_record_keys", "record_key", "revision", "source_position", "content", "extensions", "withdraw", "attachments",
		"kind", "text", "parts", "relations", "key", "parent_key", "role", "media_type", "size_bytes", "sha256", "ref", "schema_version",
		"data", "state", "error_class", "code", "poll_interval_seconds", "skip", "item_extensions", "More", "Record_Key", "blob_id", "unknown"}
	scalars := []any{nil, true, false, json.Number("0"), json.Number("1"), json.Number("-1"), json.Number("1.0"), json.Number("1e2"),
		json.Number("32"), json.Number("33"), json.Number("60"), json.Number("86400"), json.Number("1e400"), json.Number("123456789012345678901"),
		"", "x", "text", "manifest", "blob", "source", "companion", "active", "failed", "access", "a_b", "Bad", "text/plain", "a/b/c",
		strings.Repeat("ab", 32), strings.Repeat("A", 64), strings.Repeat("y", 300), "\x00", "é", "\u2028", "<&>", "\xff",
		map[string]any{}, []any{}, map[string]any{"schema_version": "1", "data": map[string]any{}}}
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		switch op := rng.Intn(10); {
		case op == 0 && len(keys) > 0:
			delete(x, keys[rng.Intn(len(keys))])
		case op == 1:
			x[names[rng.Intn(len(names))]] = scalars[rng.Intn(len(scalars))]
		case op == 2 && len(keys) > 0:
			x[keys[rng.Intn(len(keys))]] = scalars[rng.Intn(len(scalars))]
		case len(keys) > 0 && depth < 12:
			k := keys[rng.Intn(len(keys))]
			x[k] = connMutate(rng, x[k], depth+1)
		}
		return x
	case []any:
		switch op := rng.Intn(6); {
		case op == 0 && len(x) > 0:
			i := rng.Intn(len(x))
			return append(x[:i:i], x[i+1:]...)
		case op == 1 && len(x) > 0:
			return append(x, x[rng.Intn(len(x))])
		case op == 2:
			return append(x, scalars[rng.Intn(len(scalars))])
		case len(x) > 0 && depth < 12:
			i := rng.Intn(len(x))
			x[i] = connMutate(rng, x[i], depth+1)
		}
		return x
	}
	return scalars[rng.Intn(len(scalars))]
}

// connTextual applies a textual edit a re-encoded tree cannot express:
// escapes, whitespace, duplicate members, number spellings, truncation.
func connTextual(rng *rand.Rand, body []byte) []byte {
	s := string(body)
	switch rng.Intn(9) {
	case 0:
		s = strings.Replace(s, `"kind"`, `"kin\u0064"`, 1)
	case 1:
		s = strings.ReplaceAll(s, `,"`, " ,\n\t\"")
	case 2:
		s = strings.Replace(s, `{"`, `{"more":false,"`, 1)
	case 3:
		if i := strings.Index(s, `"record_key":`); i >= 0 {
			s = s[:i] + `"record_key":"dup",` + s[i:]
		}
	case 4:
		s = strings.Replace(s, `:1`, `:1.0`, 1)
	case 5:
		s = s[:rng.Intn(len(s)+1)]
	case 6:
		s = strings.Replace(s, `"text":"`, `"text":"\ud83d\ude00\u00e9\/`, 1)
	case 7:
		s = strings.Replace(s, `"`, `"\ud800`, 1+rng.Intn(3))
	}
	return []byte(s)
}

// TestCheckConnectorOutputRandomParity mutates valid pages structurally and
// textually and checks every mutant against the legacy implementation.
func TestCheckConnectorOutputRandomParity(t *testing.T) {
	ctx := context.Background()
	manifests := connPerfManifests(t)
	names := make([]string, 0, len(manifests))
	for name := range manifests {
		names = append(names, name)
	}
	sort.Strings(names)
	var seeds [][]byte
	for _, file := range []string{"valid.json", "attachments.json", "attachment-only-companion.json", "push-active.json",
		"ordered-revisions.json", "not-due.json", "submission-concurrency-maximum.json", "empty-manifest.json"} {
		seeds = append(seeds, connPerfRead(t, "responses/connector/"+file))
	}
	seeds = append(seeds, connPerfPage(3))
	rng := rand.New(rand.NewSource(34813))
	iterations := 3000
	if testing.Short() {
		iterations = 300
	}
	strict := 0
	for n := 0; n < iterations; n++ {
		var tree any
		if err := json.Unmarshal(seeds[rng.Intn(len(seeds))], &tree); err != nil {
			t.Fatal(err)
		}
		for edits := 1 + rng.Intn(3); edits > 0; edits-- {
			tree = connMutate(rng, tree, 0)
		}
		body, err := json.Marshal(tree)
		if err != nil {
			continue
		}
		if rng.Intn(3) == 0 {
			body = connTextual(rng, body)
		}
		label := fmt.Sprintf("mutant %d: %s", n, body)
		if connAssertStrictSound(t, label, body) {
			strict++
		}
		m := manifests[names[rng.Intn(len(names))]]
		api := connPerfAPIs[rng.Intn(len(connPerfAPIs))]
		cp := json.RawMessage(`{"cursor":"2026-09-29T08:30:00Z"}`)
		connSameIssues(t, label, CheckConnectorOutput(ctx, body, cp, m, api), legacyConnCheckConnectorOutput(ctx, body, cp, m, api))
	}
	if strict < iterations/10 {
		t.Fatalf("only %d of %d mutants took the strict pass", strict, iterations)
	}
}

// FuzzCheckConnectorOutputParity runs its seeds with go test; run it with
// -fuzz to search further.
func FuzzCheckConnectorOutputParity(f *testing.F) {
	for _, body := range connFetchBodies(f) {
		f.Add(body)
	}
	manifests := connPerfManifests(f)
	m := manifests["connector-companions.yaml"]
	f.Fuzz(func(t *testing.T, body []byte) {
		connAssertStrictSound(t, "fuzz", body)
		for _, api := range []string{"0.4.0", "0.26.0"} {
			connSameIssues(t, "fuzz", CheckConnectorOutput(context.Background(), body, nil, m, api),
				legacyConnCheckConnectorOutput(context.Background(), body, nil, m, api))
		}
	})
}

func connAnswerBodies(t testing.TB) [][]byte {
	var bodies [][]byte
	for _, c := range connPerfIndex(t) {
		if c.Schema == "connector-describe-attachment-response.schema.json" {
			bodies = append(bodies, connPerfRead(t, c.File))
		}
	}
	hex := strings.Repeat("0f", 32)
	for _, body := range []string{
		`{"size_bytes":1,"sha256":"` + hex + `"}`,
		`{"size_bytes":0,"sha256":"` + hex + `"}`,
		`{"size_bytes":1.0,"sha256":"` + hex + `"}`,
		`{"size_bytes":2097152,"sha256":"` + hex + `"}`,
		`{"size_bytes":1048577,"sha256":"` + hex + `"}`,
		`{"size_bytes":1,"sha256":"` + strings.ToUpper(hex) + `"}`,
		`{"size_bytes":1}`, `{"sha256":"` + hex + `"}`,
		`{"size_bytes":1,"sha256":"` + hex + `","skip":"too_large"}`,
		`{"size_bytes":1,"sha256":"` + hex + `","item_extensions":{}}`,
		`{"skip":"too_large"}`, `{"skip":"Too"}`, `{"skip":""}`, `{"skip":"` + strings.Repeat("a", 65) + `"}`,
		`{"skip":"too_large","item_extensions":{"example-mail":{"schema_version":"1","data":{"skipped":["a.pdf"]}}}}`,
		`{"skip":"too_large","item_extensions":{"example-mail":{"schema_version":"1","data":{"skipped":"a.pdf"}}}}`,
		`{"skip":"too_large","item_extensions":{"undeclared":{"schema_version":"1","data":{}}}}`,
		`{"skip":"too_large","item_extensions":{"example-mail":{"schema_version":"1"}}}`,
		`{"skip":"too_large","skip":"too_large"}`, `{"Skip":"too_large"}`, `{"sk\u0069p":"too_large"}`,
		`{}`, `[]`, `null`, ``, `{"skip":"too_large"} x`, ` {"skip" : "too_large"} `,
	} {
		bodies = append(bodies, []byte(body))
	}
	return bodies
}

func TestCheckAttachmentAnswerSinglePassParity(t *testing.T) {
	ctx := context.Background()
	strict := 0
	for i, body := range connAnswerBodies(t) {
		if answer, ok := decodeAttachmentAnswerStrict(body); ok {
			strict++
			if issues := ValidateDocument("connector-describe-attachment-response.schema.json", body); len(issues) > 0 {
				t.Fatalf("body %d: strict pass accepted a body the schema refuses: %+v", i, issues)
			}
			var want AttachmentAnswer
			if err := json.Unmarshal(body, &want); err != nil || !reflect.DeepEqual(answer, want) {
				t.Fatalf("body %d: strict answer %#v, want %#v (%v)", i, answer, want, err)
			}
		}
		for name, m := range connPerfManifests(t) {
			connSameIssues(t, fmt.Sprintf("body %d manifest %s", i, name), CheckAttachmentAnswer(ctx, body, m), legacyConnCheckAttachmentAnswer(ctx, body, m))
		}
	}
	if strict < 6 {
		t.Fatalf("only %d answers took the strict pass", strict)
	}
}

// connJSONDocs covers what compactLen and SameJSON see: whitespace, escapes,
// HTML characters, non-ASCII, numbers float64 rewrites, duplicates, depth.
func connJSONDocs() []string {
	docs := []string{"", "null", " null ", "true", "false", "0", "-0", "1", "-1", "123456789012345", "1234567890123456",
		"12345678901234567890", "1.0", "1.5", "1e2", "1E2", "1e400", "1e-400", "0.0000001", `""`, `"x"`, `"\n"`, `"\/"`,
		`"\u0041"`, `"<&>"`, `"é"`, "\"\u2028\"", "\"\xff\"", `"\ud800"`, `[]`, `{}`, ` [ 1 , 2 ] `, `{"a":1}`, `{ "a" : 1 }`,
		`{"a":1,"a":2}`, `{"a":1,"a":22}`, `{"b":{"a":1,"a":1}}`, `{"a":[1,{"b":null}],"c":"d"}`, `[1,`, `{"a"}`, `x`,
		`{"a":1}x`, `01`, `-`, `1.`, `[1,]`, `{"a":1,}`, `"` + strings.Repeat("y", 5000) + `"`,
		strings.Repeat("[", 129) + strings.Repeat("]", 129), strings.Repeat("[", 10) + strings.Repeat("]", 10)}
	var wide strings.Builder
	wide.WriteString("{")
	for i := 0; i < 40; i++ {
		if i > 0 {
			wide.WriteString(",")
		}
		fmt.Fprintf(&wide, `"k%d":%d`, i, i)
	}
	docs = append(docs, wide.String()+"}", strings.Replace(wide.String(), `"k39":39`, `"k39":39,"k3":3`, 1)+"}")
	return docs
}

func TestCompactLenAndSameJSONParity(t *testing.T) {
	docs := connJSONDocs()
	rng := rand.New(rand.NewSource(7))
	for n := 0; n < 2000; n++ {
		var b strings.Builder
		connRandomJSON(rng, &b, 0)
		docs = append(docs, b.String())
	}
	for _, a := range docs {
		if got, want := compactLen(json.RawMessage(a)), legacyConnCompactLen(json.RawMessage(a)); got != want {
			t.Fatalf("compactLen(%q) = %d, want %d", a, got, want)
		}
	}
	for i, a := range docs {
		for _, b := range []string{a, docs[(i+1)%len(docs)], strings.ReplaceAll(a, ",", " , "), "null", ""} {
			if got, want := SameJSON(json.RawMessage(a), json.RawMessage(b)), legacyConnSameJSON(json.RawMessage(a), json.RawMessage(b)); got != want {
				t.Fatalf("SameJSON(%q, %q) = %v, want %v", a, b, got, want)
			}
		}
	}
}

func connRandomJSON(rng *rand.Rand, b *strings.Builder, depth int) {
	ws := func() {
		if rng.Intn(4) == 0 {
			b.WriteString([]string{" ", "\n", "\t", "\r\n  "}[rng.Intn(4)])
		}
	}
	ws()
	switch k := rng.Intn(8); {
	case k == 0 && depth < 5:
		b.WriteString("{")
		n := rng.Intn(5)
		for i := 0; i < n; i++ {
			if i > 0 {
				b.WriteString(",")
			}
			ws()
			fmt.Fprintf(b, `"%s"`, []string{"a", "b", "c", "<", "é", `\u0061`}[rng.Intn(6)])
			ws()
			b.WriteString(":")
			connRandomJSON(rng, b, depth+1)
		}
		b.WriteString("}")
	case k == 1 && depth < 5:
		b.WriteString("[")
		n := rng.Intn(5)
		for i := 0; i < n; i++ {
			if i > 0 {
				b.WriteString(",")
			}
			connRandomJSON(rng, b, depth+1)
		}
		b.WriteString("]")
	case k == 2:
		b.WriteString([]string{`"plain"`, `"a\"b"`, `"<tag>"`, `"\u00e9t\u00e9"`, `"été"`, "\"\u2029\"", `"\t"`, `""`}[rng.Intn(8)])
	case k == 3:
		b.WriteString([]string{"0", "-0", "7", "-42", "999999999999999", "9999999999999999", "3.25", "1e3", "-1.5E-7", "1e400"}[rng.Intn(10)])
	default:
		b.WriteString([]string{"true", "false", "null", `"s"`}[rng.Intn(4)])
	}
	ws()
}

func FuzzCompactLenParity(f *testing.F) {
	for _, doc := range connJSONDocs() {
		f.Add(doc)
	}
	f.Fuzz(func(t *testing.T, doc string) {
		if got, want := compactLen(json.RawMessage(doc)), legacyConnCompactLen(json.RawMessage(doc)); got != want {
			t.Fatalf("compactLen(%q) = %d, want %d", doc, got, want)
		}
		if got, want := SameJSON(json.RawMessage(doc), json.RawMessage(doc)), legacyConnSameJSON(json.RawMessage(doc), json.RawMessage(doc)); got != want {
			t.Fatalf("SameJSON(%q, itself) = %v, want %v", doc, got, want)
		}
	})
}

func TestContainsSecretParity(t *testing.T) {
	secrets := []string{"", "short", "plain-token-123", `quo"te-secret`, `back\slash-secret`, "<html>&secret", "tab\tsecret",
		"nul\x00secret", "été-secret-é", "line\u2028separator", "bad\xffutf8-secret", "sk_live_0123456789"}
	bodies := []string{"", `{"token":"plain-token-123"}`, `{"t":"quo\"te-secret"}`, `{"t":"back\\slash-secret"}`,
		`{"t":"\u003chtml\u003e\u0026secret"}`, `{"t":"tab\tsecret"}`, `{"t":"nul\u0000secret"}`, `{"t":"été-secret-é"}`,
		`{"t":"line\u2028separator"}`, `{"t":"bad\ufffdutf8-secret"}`, "raw quo\"te-secret", "raw <html>&secret", "nothing here"}
	for _, body := range bodies {
		for _, secret := range secrets {
			for _, list := range [][]string{{secret}, {"", secret}, {secret, "plain-token-123"}} {
				if got, want := ContainsSecret([]byte(body), list), legacyConnContainsSecret([]byte(body), list); got != want {
					t.Fatalf("ContainsSecret(%q, %q) = %v, want %v", body, list, got, want)
				}
			}
		}
	}
	if !ContainsSecret([]byte(`{"t":"quo\"te-secret"}`), []string{`quo"te-secret`}) {
		t.Fatal("a JSON-escaped secret must be found")
	}
}

func TestValidateConnectorAPIBodyParity(t *testing.T) {
	schemas := []string{"", `{"type":"object","required":["event"],"properties":{"event":{"type":"string","minLength":2}}}`,
		`{"type":5}`, `{"$ref":"https://example.org/x.json"}`, `not json`, `true`, `{"type":"array","items":{"type":"integer"}}`}
	bodies := []string{`{"event":"push"}`, `{"event":"x"}`, `{}`, `[1,2]`, `[1,"a"]`, `null`, `not json`, ``}
	for round := 0; round < 2; round++ { // the second round hits the compiled-schema cache
		for _, schema := range schemas {
			for _, body := range bodies {
				connSameIssues(t, fmt.Sprintf("round %d schema %q body %q", round, schema, body),
					ValidateConnectorAPIBody([]byte(schema), []byte(body)), legacyConnValidateConnectorAPIBody([]byte(schema), []byte(body)))
			}
		}
	}
}

// connPerfPage builds a fetch page of n items alternating text items with
// extensions and Manifest items with a text Part and an attachment.
func connPerfPage(n int) []byte {
	var sb strings.Builder
	sb.WriteString(`{"items":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		if i%2 == 0 {
			fmt.Fprintf(&sb, `{"record_key":"article-%d","revision":"etag-%d","source_position":"2026-09-29T08:30:00Z","content":{"kind":"text","text":"Harbour workers vote to strike over pay, item %d."},"extensions":{"example-mail":{"schema_version":"1","data":{"skipped":["a","b"]}}}}`, i, i, i)
		} else {
			fmt.Fprintf(&sb, `{"record_key":"<m%d@example.org>","revision":"sha256:rev-%d","content":{"kind":"manifest","parts":[{"key":"title","role":"title","content":{"kind":"text","text":"Port reopens"}},{"key":"body","role":"body","content":{"kind":"text","text":"The port reopened on Tuesday."}}]},"attachments":[{"key":"attachment-01","parent_key":"body","role":"attachment","media_type":"application/pdf","size_bytes":48213,"extensions":{"example-mail.attachment":{"schema_version":"1","data":{"name":"report.pdf"}}},"ref":"att:m1/a1"}]}`, i, i)
		}
	}
	sb.WriteString(`],"checkpoint":{"cursor":"2026-09-29T08:30:00Z","seen":[1,2,3]},"more":true,"reads":3,"diagnostics":{"feed_title":"News"}}`)
	return []byte(sb.String())
}

func BenchmarkCheckConnectorOutputPaired(b *testing.B) {
	ctx := context.Background()
	m := connPerfManifests(b)["connector-attachments.yaml"]
	for _, n := range []int{10, 100} {
		raw := connPerfPage(n)
		if issues := CheckConnectorOutput(ctx, raw, nil, m, "0.4.0"); len(issues) > 0 {
			b.Fatal(issues)
		}
		for _, impl := range []struct {
			name  string
			check func(context.Context, []byte, json.RawMessage, *Manifest, string) []Issue
		}{{"legacy", legacyConnCheckConnectorOutput}, {"single_pass", CheckConnectorOutput}} {
			b.Run(fmt.Sprintf("items=%d/%s", n, impl.name), func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(raw)))
				for b.Loop() {
					impl.check(ctx, raw, nil, m, "0.4.0")
				}
			})
		}
	}
}

func BenchmarkCheckAttachmentAnswerPaired(b *testing.B) {
	ctx := context.Background()
	m := connPerfManifests(b)["connector-attachments.yaml"]
	for _, body := range []struct{ name, raw string }{
		{"exact", `{"size_bytes":48213,"sha256":"` + strings.Repeat("0f", 32) + `"}`},
		{"skip", `{"skip":"too_large","item_extensions":{"example-mail":{"schema_version":"1","data":{"skipped":["a.pdf"]}}}}`},
	} {
		for _, impl := range []struct {
			name  string
			check func(context.Context, []byte, *Manifest) []Issue
		}{{"legacy", legacyConnCheckAttachmentAnswer}, {"single_pass", CheckAttachmentAnswer}} {
			b.Run(body.name+"/"+impl.name, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					impl.check(ctx, []byte(body.raw), m)
				}
			})
		}
	}
}

func BenchmarkCompactLenPaired(b *testing.B) {
	var sb strings.Builder
	sb.WriteString(`{"cursor":"2026-09-29T08:30:00Z","seen":[`)
	for i := 0; i < 500; i++ {
		if i > 0 {
			sb.WriteString(", ")
		}
		fmt.Fprintf(&sb, `{"id":"item-%d","etag":%d}`, i, i*7)
	}
	sb.WriteString("]}")
	raw := json.RawMessage(sb.String())
	for _, impl := range []struct {
		name string
		f    func(json.RawMessage) int
	}{{"legacy", legacyConnCompactLen}, {"streaming", compactLen}} {
		b.Run(impl.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(raw)))
			for b.Loop() {
				impl.f(raw)
			}
		})
	}
	for _, impl := range []struct {
		name string
		f    func(a, b json.RawMessage) bool
	}{{"legacy", legacyConnSameJSON}, {"fast", SameJSON}} {
		b.Run("SameJSON/"+impl.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				impl.f(raw, raw)
			}
		})
	}
}

func BenchmarkContainsSecretPaired(b *testing.B) {
	body := bytes.Repeat([]byte(`{"title":"Harbour workers vote","text":"The port reopened on Tuesday."},`), 200)
	secrets := []string{"sk_live_0123456789abcdef", "refresh-token-abcdefgh", "client-secret-xyz123"}
	for _, impl := range []struct {
		name string
		f    func([]byte, []string) bool
	}{{"legacy", legacyConnContainsSecret}, {"fast", ContainsSecret}} {
		b.Run(impl.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				impl.f(body, secrets)
			}
		})
	}
}

func BenchmarkValidateConnectorAPIBodyPaired(b *testing.B) {
	schema := []byte(`{"type":"object","required":["event","payload"],"properties":{"event":{"type":"string","enum":["push","delete"]},"payload":{"type":"object","properties":{"id":{"type":"string","pattern":"^[a-z0-9-]+$"},"size":{"type":"integer","minimum":0}}}}}`)
	body := []byte(`{"event":"push","payload":{"id":"item-42","size":1024}}`)
	for _, impl := range []struct {
		name string
		f    func(schema, body []byte) []Issue
	}{{"legacy", legacyConnValidateConnectorAPIBody}, {"cached", ValidateConnectorAPIBody}} {
		b.Run(impl.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				impl.f(schema, body)
			}
		})
	}
}
