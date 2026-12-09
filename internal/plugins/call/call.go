// Package call owns the policy of an engine invocation of a pinned plugin.
// Activity and whole-search deadlines remain outer envelopes; each invocation
// checks its pin and runs within the contribution's deadline inside them.
package call

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/connectors"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/monitoring"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/plugins/devhost"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

const (
	Normalize            = "normalize"
	SegmentAndEmbed      = "segment_and_embed"
	EmbedQuery           = "embed_query"
	SearchRound          = "search_round"
	EvaluateSubscription = "evaluate_subscription"
	ConnectorFetch       = "connector_fetch"
	CheckCredential      = "check_credential"
	ConnectorReceive     = "connector_receive"
	DescribeAttachment   = "describe_attachment"
	UploadAttachment     = "upload_attachment"
	ReadSmallAttachment  = "read_small_attachment"
)

// Build creates a request after discovery, using the API the peer actually
// serves. ctx carries the invocation deadline, including discovery.
type Build func(context.Context, string) ([]byte, error)

// Check applies contribution-specific output validation inside the deadline.
type Check func(context.Context, []byte) []plugins.Issue

// Timeout is the shared policy for invocation and input-reference lifetime.
func Timeout(pin *plugins.Pin, operation string) time.Duration {
	return plugins.InvocationTimeout(pin, operation)
}

// Discover refuses cancelled/stopped work and verifies the installed digest,
// identity and protocol before a caller prepares expensive input references.
func Discover(ctx context.Context, pin *plugins.Pin) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout(pin, Normalize))
	defer cancel()
	return discover(ctx, pin, keyFor(pin), discoveryTTL())
}

func discover(ctx context.Context, pin *plugins.Pin, key discoveryKey, ttl time.Duration) (string, error) {
	if err := guard(ctx, pin); err != nil {
		return "", err
	}
	ctx, err := plugins.SigningContext(ctx, pin)
	if err != nil {
		return "", fmt.Errorf("%w: %w", plugins.ErrUnavailable, err)
	}
	if ttl == 0 {
		return verifyDiscovery(ctx, pin)
	}
	served, err := discoveries.get(ctx, key, pin, ttl)
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("%w: %w", plugins.ErrUnavailable, err)
	}
	return served, err
}

func guard(ctx context.Context, pin *plugins.Pin) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", plugins.ErrUnavailable, err)
	}
	if plugins.Stopped(ctx, pin) {
		return fmt.Errorf("%w: a rollback stopped this work, and %s@%s has left the active plan", plugins.ErrUnavailable, pin.Manifest.ID, pin.Manifest.Version)
	}
	return nil
}

// Invoke sends a request built from the API served by the peer. It shares
// discovery, deadlines, signing and result classification with RequestBody.Invoke.
func Invoke(ctx context.Context, pin *plugins.Pin, operation string, build Build, check Check, secrets []string) (*devhost.Result, error) {
	return invokeRequest(ctx, pin, operation, func(ctx context.Context, served string) ([]byte, error) {
		body, err := build(ctx, served)
		if err != nil {
			return nil, err
		}
		return identify(pin, operation, body)
	}, check, secrets)
}

func invokeRequest(ctx context.Context, pin *plugins.Pin, operation string, build Build, check Check, secrets []string) (*devhost.Result, error) {
	invoke := ctx
	cancel := func() {}
	if timeout := Timeout(pin, operation); timeout > 0 {
		invoke, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()
	key, ttl := keyFor(pin), discoveryTTL()
	served, err := discover(invoke, pin, key, ttl)
	if err != nil {
		return nil, invocationFailure(ctx, invoke, operation, err)
	}
	body, err := build(invoke, served)
	if err != nil {
		if invoke.Err() != nil {
			return nil, invocationFailure(ctx, invoke, operation, err)
		}
		return nil, err
	}
	if err = guard(invoke, pin); err != nil {
		return nil, invocationFailure(ctx, invoke, operation, err)
	}
	invoke, err = plugins.SigningContext(invoke, pin)
	if err != nil {
		return nil, invocationFailure(ctx, invoke, operation, err)
	}
	invalidated := false
	invalidate := func() {
		if ttl > 0 && !invalidated {
			discoveries.invalidate(key)
			invalidated = true
		}
	}
	invoke = devhost.WithResponseCheck(invoke, func(status int, header http.Header) error {
		if (status >= 300 && status <= 399) || status == http.StatusUnauthorized || status == http.StatusNotFound || status == http.StatusMethodNotAllowed || (status >= 500 && status <= 599) {
			invalidate()
		}
		for _, digest := range header.Values("X-Quivr-Manifest-Digest") {
			if digest != pin.ManifestDigest {
				invalidate()
				return fmt.Errorf("%w: response does not match the pinned manifest digest", plugins.ErrUnavailable)
			}
		}
		return nil
	})
	validate := func(b []byte) []plugins.Issue {
		if check == nil {
			return nil
		}
		return check(invoke, b)
	}
	m := &pin.Manifest
	var result *devhost.Result
	switch operation {
	case Normalize:
		result, err = devhost.InvokeNormalizerWith(invoke, pin.Endpoint, body, plugins.MaxResponseBytes(m), validate)
	case SegmentAndEmbed:
		result, err = devhost.InvokeSegmentAndEmbed(invoke, pin.Endpoint, body, plugins.IngestionMaxResponseBytes(m), validate)
	case EmbedQuery:
		result, err = devhost.InvokeEmbedQuery(invoke, pin.Endpoint, body, validate)
	case SearchRound:
		result, err = devhost.InvokeSearch(invoke, pin.Endpoint, body, plugins.RetrievalMaxResponseBytes(m), validate)
	case EvaluateSubscription:
		result, err = devhost.InvokeSubscriptionWith(invoke, pin.Endpoint, body, plugins.SubscriptionMaxResponseBytes(m), validate)
	case ConnectorFetch:
		result, err = devhost.InvokeConnectorFetch(invoke, pin.Endpoint, body, plugins.ConnectorMaxResponseBytes(m), validate)
	case CheckCredential:
		result, err = devhost.InvokeCheckCredential(invoke, pin.Endpoint, body)
	case ConnectorReceive:
		result, err = devhost.InvokeConnectorReceive(invoke, pin.Endpoint, body, plugins.ConnectorMaxResponseBytes(m), validate)
	case DescribeAttachment:
		result, err = devhost.InvokeDescribeAttachment(invoke, pin.Endpoint, body, validate)
	case UploadAttachment:
		result, err = devhost.InvokeUploadAttachment(invoke, pin.Endpoint, body)
	case ReadSmallAttachment:
		result, err = devhost.InvokeReadSmallAttachment(invoke, pin.Endpoint, body)
	default:
		return nil, fmt.Errorf("unknown plugin operation %q", operation)
	}
	if err != nil {
		var transportErr *devhost.TransportError
		if errors.As(err, &transportErr) {
			invalidate()
		}
		return result, invocationFailure(ctx, invoke, operation, err)
	}
	if err := guard(invoke, pin); err != nil {
		return result, invocationFailure(ctx, invoke, operation, err)
	}
	return result, judge(pin, operation, result, secrets)
}

// Every phase shares the same deadline accounting. Parent cancellation belongs
// to the activity/search envelope; only our inner expiry consumes plugin budget.
func invocationFailure(parent, invoke context.Context, operation string, err error) error {
	if parent.Err() == nil {
		var timeout net.Error
		switch {
		case errors.Is(invoke.Err(), context.DeadlineExceeded):
			err = errors.Join(plugins.ErrCallDeadline, workqueue.DependencyTimeout, err)
		case errors.As(err, &timeout) && timeout.Timeout():
			err = errors.Join(workqueue.DependencyTimeout, err)
		}
	}
	return unavailable(operation, err)
}

func connectorOperation(operation string) bool {
	switch operation {
	case ConnectorFetch, CheckCredential, ConnectorReceive, DescribeAttachment, UploadAttachment, ReadSmallAttachment:
		return true
	}
	return false
}
func unavailable(operation string, err error) error {
	if connectorOperation(operation) {
		classified := connectors.TransientError("plugin_unavailable")
		if errors.Is(err, plugins.ErrUnavailable) {
			return fmt.Errorf("%w: %w", classified, plugins.ErrUnavailable)
		}
		return classified
	}
	if operation == EvaluateSubscription {
		return fmt.Errorf("%w: %w", monitoring.ErrEvaluatorUnavailable, err)
	}
	return fmt.Errorf("%w: %w", plugins.ErrUnavailable, err)
}

// judge keeps operation-specific public semantics in the same module as the
// shared transport classification. Callers only decode checked success data.
func judge(pin *plugins.Pin, operation string, result *devhost.Result, secrets []string) error {
	if result == nil {
		return unavailable(operation, plugins.ErrUnavailable)
	}
	if connectorOperation(operation) {
		// The archive read returns source bytes on success, not a plugin
		// control message. Error envelopes still go through secret scanning.
		rawArchiveMember := operation == ReadSmallAttachment && result.Status == http.StatusOK
		if !rawArchiveMember && plugins.ContainsSecret(result.Body, secrets) {
			return connectors.SourceError("credential_leak")
		}
		if e := result.Error; e != nil {
			if len(plugins.ConnectorErrorIssues(e.Class, e.Retryable)) > 0 {
				return connectors.SourceError("plugin_invalid_error")
			}
			return &connectors.Error{Class: connectors.ErrorClass(e.Class), Code: e.Code, RetryAfter: time.Duration(e.RetryAfterSeconds) * time.Second}
		}
		if len(result.Issues) > 0 {
			if result.Status != 200 || result.Issues[0].Code == devhost.CodeInvalidErrorEnvelope {
				return unavailable(operation, plugins.ErrUnavailable)
			}
			if result.Issues[0].Code == plugins.CodeAttachmentsUnsupported {
				return connectors.SourceError("attachments_unsupported")
			}
			return connectors.SourceError("plugin_invalid_response")
		}
		return nil
	}
	if e := result.Error; e != nil {
		_, hasRetryAfter := monitoring.ParseRetryAfter(result.RetryAfter, time.Now())
		declared := &plugins.PluginError{Status: result.Status, Code: plugins.BoundedDiagnostic(e.Code, 256), Message: plugins.BoundedDiagnostic(e.Message, 1000), Retryable: e.Retryable, HasRetryAfter: hasRetryAfter}
		switch operation {
		case EvaluateSubscription:
			if e.Retryable {
				return errors.Join(monitoring.ErrEvaluation, monitoring.ErrEvaluationRetryable, declared)
			}
			return errors.Join(monitoring.ErrEvaluation, declared)
		case SegmentAndEmbed:
			if !e.Retryable {
				return errors.Join(refused(pin, "%s@%s refused it (%s): %s", pin.Manifest.ID, pin.Manifest.Version, plugins.BoundedDiagnostic(e.Code, 256), plugins.BoundedDiagnostic(e.Message, 256)), declared)
			}
		case EmbedQuery:
			if !e.Retryable {
				if e.Code == "query_too_long" {
					return publicerr.WithDetail(retrieval.ErrQueryTooLong, "%s", plugins.BoundedDiagnostic(e.Message, 256))
				}
				return content.ErrInvalid
			}
		case SearchRound:
			if !e.Retryable {
				return fmt.Errorf("%w: %s: %s", content.ErrInvalid, declared.Code, declared.Message)
			}
		}
		return declared
	}
	if len(result.Issues) > 0 {
		if operation == SearchRound && result.Issues[0].Code == devhost.CodeResponseTooLarge {
			return fmt.Errorf("%w: %s", retrieval.ErrPluginInvalid, plugins.DescribeIssues(result.Issues))
		}
		if result.Status != 200 || result.Issues[0].Code == devhost.CodeInvalidErrorEnvelope || operation == SearchRound {
			err := unavailable(operation, errors.New(plugins.DescribeIssues(result.Issues)))
			if result.Status == http.StatusTooManyRequests {
				return errors.Join(err, workqueue.ProviderThrottled)
			}
			if _, ok := monitoring.ParseRetryAfter(result.RetryAfter, time.Now()); result.Status == http.StatusServiceUnavailable && ok {
				return errors.Join(err, workqueue.ProviderThrottled)
			}
			return err
		}
		switch operation {
		case SegmentAndEmbed, EmbedQuery:
			return refused(pin, "%s@%s gave an answer the engine refuses: %s", pin.Manifest.ID, pin.Manifest.Version, plugins.BoundedDiagnostic(plugins.DescribeIssues(result.Issues), 256))
		case EvaluateSubscription:
			return fmt.Errorf("%w: %s", monitoring.ErrEvaluationInvalid, plugins.DescribeIssues(result.Issues))
		default:
			return &plugins.InvalidOutput{Issues: result.Issues}
		}
	}
	return nil
}
func refused(pin *plugins.Pin, format string, args ...any) error {
	return &content.Refusal{Reason: content.Diagnostic{Code: content.ErrIngestionRefused.Error(), Message: plugins.BoundedDiagnostic(fmt.Sprintf(format, args...), 1000), Plugin: pin.Manifest.ID, PluginVersion: pin.Manifest.Version, Contribution: "ingestion"}}
}

// Bytes adapts an already built request for operations independent of discovery.
func Bytes(body []byte) Build {
	return func(context.Context, string) ([]byte, error) { return body, nil }
}

// RequestBody binds a canonical wire request to its pin and operation.
type RequestBody struct {
	pin       *plugins.Pin
	operation string
	body      []byte
}

func (r RequestBody) Len() int { return len(r.body) }

// JSON returns a copy for callers that need to inspect the wire request.
func (r RequestBody) JSON() []byte { return bytes.Clone(r.body) }

// Invoke sends the request through the shared invocation policy.
func (r RequestBody) Invoke(ctx context.Context, check Check) (*devhost.Result, error) {
	return invokeRequest(ctx, r.pin, r.operation, Bytes(r.body), check, nil)
}

func normalizerKey(pin *plugins.Pin, org, version, sha256 string) string {
	return plugins.NormalizerKey(pin.Generation(), "normalizer", org, version, sha256)
}

// NormalizerBody stamps the canonical key before encoding a typed request.
func NormalizerBody(pin *plugins.Pin, r plugins.NormalizerRequest) (RequestBody, error) {
	r.IdempotencyKey = normalizerKey(pin, r.OrganizationID, r.RecordVersionID, r.Input.SHA256)
	body, err := plugins.BuildNormalizerRequest(r)
	return RequestBody{pin, Normalize, body}, err
}

// BuiltNormalizerBody accepts a request already built and schema-checked by
// normalization.Service. Reuse its wire encoding after checking the identity.
func BuiltNormalizerBody(pin *plugins.Pin, body []byte) (RequestBody, string, error) {
	var identity struct {
		Key     string `json:"idempotency_key"`
		Org     string `json:"organization_id"`
		Version string `json:"record_version_id"`
		Input   struct {
			SHA256 string `json:"sha256"`
		} `json:"input"`
	}
	if err := json.Unmarshal(body, &identity); err != nil {
		return RequestBody{}, identity.Org, err
	}
	if identity.Key == normalizerKey(pin, identity.Org, identity.Version, identity.Input.SHA256) {
		return RequestBody{pin, Normalize, bytes.Clone(body)}, identity.Org, nil
	}
	var r plugins.NormalizerRequest
	if err := json.Unmarshal(body, &r); err != nil {
		return RequestBody{}, identity.Org, err
	}
	request, err := NormalizerBody(pin, r)
	return request, r.OrganizationID, err
}

// SegmentAndEmbedBody stamps the canonical key before encoding a typed request.
func SegmentAndEmbedBody(pin *plugins.Pin, r plugins.SegmentAndEmbedRequest) (RequestBody, error) {
	return segmentAndEmbedBody(pin, r, nil)
}

// SegmentAndEmbedPageBody also binds the key to the host's source position.
func SegmentAndEmbedPageBody(pin *plugins.Pin, r plugins.SegmentAndEmbedRequest, position []byte) (RequestBody, error) {
	return segmentAndEmbedBody(pin, r, position)
}

func segmentAndEmbedBody(pin *plugins.Pin, r plugins.SegmentAndEmbedRequest, position []byte) (RequestBody, error) {
	key := plugins.IngestionKey(pin.Generation(), r.OrganizationID, r.Version.RecordVersionID, r.Spaces)
	if r.Page != nil {
		seed := r.IdempotencyKey
		if position != nil {
			seed = key + "-" + content.Hash(position)
		}
		// The opaque continuation distinguishes identical windows at different
		// source positions. Bind it to this owner and input.
		page, err := json.Marshal([]any{seed, r.Parts, r.Page})
		if err != nil {
			return RequestBody{}, err
		}
		key = content.StableID("ingestion_page", key, content.Hash(page))
	}
	r.IdempotencyKey = key
	body, err := plugins.BuildSegmentAndEmbedRequest(r)
	return RequestBody{pin, SegmentAndEmbed, body}, err
}

// SubscriptionBody stamps the canonical key before encoding a typed request.
func SubscriptionBody(pin *plugins.Pin, r plugins.SubscriptionRequest) (RequestBody, error) {
	subscription := pin.Manifest.Contributions.Subscription
	r.IdempotencyKey = plugins.SubscriptionKey(plugins.SubscriptionKeyInput{
		Generation: pin.Generation(), OrganizationID: r.OrganizationID, VersionID: r.Record.RecordVersionID,
		Enriched: r.Record.Enriched, Evaluations: r.Evaluations, IncludeVectors: subscription != nil && subscription.Vectors != nil,
		VectorSpaceID: r.Record.VectorSpaceID, VectorsReady: r.Record.VectorsReady,
	})
	body, err := plugins.BuildSubscriptionRequest(r)
	return RequestBody{pin, EvaluateSubscription, body}, err
}

// identify keeps canonical keys for callers that still supply wire JSON.
func identify(pin *plugins.Pin, operation string, body []byte) ([]byte, error) {
	var request RequestBody
	var err error
	switch operation {
	case Normalize:
		var r plugins.NormalizerRequest
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, err
		}
		request, err = NormalizerBody(pin, r)
	case SegmentAndEmbed:
		var r plugins.SegmentAndEmbedRequest
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, err
		}
		request, err = SegmentAndEmbedBody(pin, r)
	case EvaluateSubscription:
		var r plugins.SubscriptionRequest
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, err
		}
		request, err = SubscriptionBody(pin, r)
	default:
		return body, nil
	}
	return request.body, err
}
