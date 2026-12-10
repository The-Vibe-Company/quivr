package plugins

import "slices"

// Feature names a versioned addition to the Plugin API.
type Feature string

const (
	FeatureNormalizer                     Feature = "normalizer"
	FeatureSubscription                   Feature = "subscription"
	FeatureConnector                      Feature = "connector"
	FeatureInstanceScope                  Feature = "instance_scope"
	FeatureAttachments                    Feature = "attachments"
	FeaturePush                           Feature = "push"
	FeatureIngestion                      Feature = "ingestion"
	FeatureRetrieval                      Feature = "retrieval"
	FeatureSegmentsOnly                   Feature = "segments_only"
	FeatureInputPrice                     Feature = "input_price"
	FeatureSubscriptionVectors            Feature = "subscription_vectors"
	FeatureConnectorAPI                   Feature = "connector_api"
	FeatureConnectorSignature             Feature = "connector_signature"
	FeatureInstanceToken                  Feature = "instance_token"
	FeatureProfileCandidates              Feature = "profile_candidates"
	FeatureProfileCandidateMode           Feature = "profile_candidate_mode"
	FeatureSignedCalls                    Feature = "signed_calls"
	FeatureConnectorSubmissionConcurrency Feature = "connector_submission_concurrency"
	FeatureConnectorAttachmentOnly        Feature = "connector_attachment_only"
	FeatureCoverageSnapshots              Feature = "coverage_snapshots"
	FeatureMultiPartSegments              Feature = "multi_part_segments"
	FeatureIngestionPages                 Feature = "ingestion_pages"
	FeatureConnectorOrderedRecords        Feature = "connector_ordered_records"
	FeatureMultimodalIngestion            Feature = "multimodal_ingestion"
	FeatureDeepCandidatePools             Feature = "deep_candidate_pools"
	FeatureRichRetrievalCandidates        Feature = "rich_retrieval_candidates"
	FeatureNormalizerDerivatives          Feature = "normalizer_derivatives"
	FeatureMultimodalQuery                Feature = "multimodal_query"
	FeatureMultimodalRetrieval            Feature = "multimodal_retrieval"
	FeatureCandidateThumbnails            Feature = "candidate_thumbnails"
	FeatureRegionFilters                  Feature = "region_filters"
	FeatureKeywordMatch                   Feature = "keyword_match"
	FeatureQueryTargetModalities          Feature = "query_target_modalities"
	FeatureDepictedPersons                Feature = "depicted_persons"
	FeatureCompanionAttachments           Feature = "companion_attachments"
	FeatureUnlabeledRegionFilter          Feature = "unlabeled_region_filter"
	FeatureCandidateTemporal              Feature = "candidate_temporal"
	FeatureInheritedListener              Feature = "inherited_listener"
)

// FeatureDefinition records the public history and manifest admission rules.
// Since is the only source of Plugin API versions, including SDK declarations
// and the generated reference sections (make generate).
type FeatureDefinition struct {
	Feature             Feature
	Since, Description  string
	Contribution, Field string
}

var featureTable = []FeatureDefinition{
	{FeatureNormalizer, "0.1.0", "Normalizer Contribution", "normalizer", ""},
	{FeatureSubscription, "0.2.0", "Subscription Contribution", "subscription", ""},
	{FeatureConnector, "0.3.0", "Connector Contribution", "connector", ""},
	{FeatureInstanceScope, "0.3.1", "Connector instance scope, declared checkpoint bound, underscores in identifiers", "", ""},
	{FeatureAttachments, "0.4.0", "Connector attachments", "", "/contributions/connector/attachments"},
	{FeaturePush, "0.5.0", "Connector push mode and webhook URL", "", ""},
	{FeatureIngestion, "0.6.0", "Ingestion Contribution", "ingestion", ""},
	{FeatureRetrieval, "0.7.0", "Retrieval Contribution", "retrieval", ""},
	{FeatureSegmentsOnly, "0.8.0", "Segment-only segment_and_embed requests", "", ""},
	{FeatureInputPrice, "0.9.0", "Vector space input_price", "", ""},
	{FeatureSubscriptionVectors, "0.10.0", "Subscription Part and query vectors", "", "/contributions/subscription/vectors"},
	{FeatureConnectorAPI, "0.11.0", "Connector API routes secured by a Quivr key", "", ""},
	{FeatureConnectorSignature, "0.12.0", "Connector signature freshness and replay protection", "", ""},
	{FeatureInstanceToken, "0.12.0", "Instance-scoped bearer tokens for connector API routes", "", ""},
	{FeatureProfileCandidates, "0.12.0", "Profile candidates, declared retrieval dependencies and shared search budgets", "", "/requires"},
	{FeatureProfileCandidateMode, "0.13.0", "Optional search mode override for profile candidates", "", ""},
	{FeatureSignedCalls, "0.14.0", "Signed engine requests with per-plugin audience and body digest", "", ""},
	{FeatureConnectorSubmissionConcurrency, "0.15.0", "Bounded concurrent connector item submissions", "", ""},
	{FeatureConnectorAttachmentOnly, "0.15.0", "Raw connector Blob input through a source attachment", "", ""},
	{FeatureCoverageSnapshots, "0.16.0", "Informational coverage snapshots with unknown state and age", "", ""},
	{FeatureMultiPartSegments, "0.17.0", "Ingestion segments spanning ordered ranges from multiple Parts", "", ""},
	{FeatureIngestionPages, "0.18.0", "Bounded ingestion pages with complete source coverage and durable negotiated cuts", "", "/contributions/ingestion/paging"},
	{FeatureConnectorOrderedRecords, "0.19.0", "Optional connector pages with ordered revisions of each record", "", ""},
	{FeatureMultimodalIngestion, "0.20.0", "Multimodal image ingestion with Blob Part references and segment region provenance", "", ""},
	{FeatureDeepCandidatePools, "0.21.0", "Retrieval candidate pools above 100 (up to 400)", "", ""},
	{FeatureRichRetrievalCandidates, "0.21.0", "Retrieval candidate title, common metadata, passage ordinals and opt-in lead passages", "", ""},
	{FeatureNormalizerDerivatives, "0.22.0", "Normalizer Blob Part image facts and bounded inline derivatives the engine verifies and stores", "", ""},
	{FeatureMultimodalQuery, "0.23.0", "Image query_modalities and embed_query, Blob Part dimensions, and segment modality and temporal anchors", "", ""},
	{FeatureMultimodalRetrieval, "0.23.0", "Retrieval query modality and query Blob, modality scope and filters, and candidate modality", "", ""},
	{FeatureCandidateThumbnails, "0.24.0", "Opt-in bounded thumbnail bytes on the top image candidates of a retrieval request", "", ""},
	{FeatureRegionFilters, "0.24.0", "Retrieval candidate filters on segment image region labels", "", ""},
	{FeatureKeywordMatch, "0.24.0", "Opt-in keyword match operator on bm25 and hybrid candidate requests", "", ""},
	{FeatureQueryTargetModalities, "0.24.0", "embed_query target modalities of a text query from a modality-filtered candidate request", "", ""},
	{FeatureDepictedPersons, "0.25.0", "Common metadata persons: the people shown in the media, on plugin output and retrieval candidates", "", ""},
	{FeatureCompanionAttachments, "0.26.0", "Companion attachments beside a connector's source attachment, published as Blob Parts of the normalized Version", "", ""},
	{FeatureUnlabeledRegionFilter, "0.27.0", "Select unlabeled segments in retrieval candidate region filters", "", ""},
	{FeatureCandidateTemporal, "0.28.0", "Optional timestamps on retrieval candidates", "", ""},
	{FeatureInheritedListener, "0.29.0", "Inherited TCP listener for local plugin launches", "", "/run/inherit_listener"},
}

// FeatureTable returns the introduction history, oldest first.
func FeatureTable() []FeatureDefinition { return slices.Clone(featureTable) }

// FeatureSince returns the version that introduced feature, or empty if unknown.
func FeatureSince(feature Feature) string {
	for _, row := range featureTable {
		if row.Feature == feature {
			return row.Since
		}
	}
	return ""
}

// ContributionFeature identifies the versioned feature for a contribution.
func ContributionFeature(name string) (Feature, bool) {
	for _, row := range featureTable {
		if row.Contribution == name {
			return row.Feature, true
		}
	}
	return "", false
}

// SupportedPluginAPIVersions are the versions the engine serves, oldest first.
var SupportedPluginAPIVersions = supportedAPIs()

func supportedAPIs() []string {
	var versions []string
	for _, row := range featureTable {
		if !slices.Contains(versions, row.Since) {
			versions = append(versions, row.Since)
		}
	}
	return versions
}

// PluginAPIVersion is the newest Plugin API this engine implements.
var PluginAPIVersion = SupportedPluginAPIVersions[len(SupportedPluginAPIVersions)-1]

// API is an immutable, resolved Plugin API version. Its features are computed
// once for each supported version; callers ask Speaks instead of comparing versions.
type API struct {
	Version  string
	features map[Feature]bool
}

func (a API) Speaks(feature Feature) bool { return a.features[feature] }

var resolvedAPIs = func() map[string]API {
	apis := make(map[string]API, len(SupportedPluginAPIVersions))
	for _, version := range SupportedPluginAPIVersions {
		v, err := ParseVersion(version)
		if err != nil {
			panic(err)
		}
		features := make(map[Feature]bool, len(featureTable))
		for _, row := range featureTable {
			since, err := ParseVersion(row.Since)
			if err != nil {
				panic(err)
			}
			features[row.Feature] = v.Compare(since) >= 0
		}
		apis[version] = API{Version: version, features: features}
	}
	return apis
}()

// ResolveAPI returns the features of a supported version. Unsupported or
// malformed versions speak no features; discovery validation refuses them.
func ResolveAPI(version string) API { return resolvedAPIs[version] }

// NegotiatePluginAPI returns the highest supported version the range admits.
func NegotiatePluginAPI(r Range) (string, bool) {
	for i := len(SupportedPluginAPIVersions) - 1; i >= 0; i-- {
		version := SupportedPluginAPIVersions[i]
		v, _ := ParseVersion(version)
		if r.Contains(v) {
			return version, true
		}
	}
	return "", false
}

func admitsFeature(r Range, feature Feature) (Version, bool) {
	minimum, _ := ParseVersion(FeatureSince(feature))
	version, ok := NegotiatePluginAPI(r)
	return minimum, ok && ResolveAPI(version).Speaks(feature)
}
