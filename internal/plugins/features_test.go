package plugins_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

// The public Plugin API history is the independent contract for this table.
// Wrong introduction versions can send new fields to strict older plugins.
func TestPluginAPIFeatureIntroductions(t *testing.T) {
	for _, tc := range []struct {
		feature       plugins.Feature
		before, since string
	}{
		{plugins.FeatureNormalizer, "", "0.1.0"},
		{plugins.FeatureSubscription, "0.1.0", "0.2.0"},
		{plugins.FeatureConnector, "0.2.0", "0.3.0"},
		{plugins.FeatureInstanceScope, "0.3.0", "0.3.1"},
		{plugins.FeatureAttachments, "0.3.1", "0.4.0"},
		{plugins.FeaturePush, "0.4.0", "0.5.0"},
		{plugins.FeatureIngestion, "0.5.0", "0.6.0"},
		{plugins.FeatureRetrieval, "0.6.0", "0.7.0"},
		{plugins.FeatureSegmentsOnly, "0.7.0", "0.8.0"},
		{plugins.FeatureInputPrice, "0.8.0", "0.9.0"},
		{plugins.FeatureSubscriptionVectors, "0.9.0", "0.10.0"},
		{plugins.FeatureConnectorAPI, "0.10.0", "0.11.0"},
		{plugins.FeatureConnectorSignature, "0.11.0", "0.12.0"},
		{plugins.FeatureInstanceToken, "0.11.0", "0.12.0"},
		{plugins.FeatureProfileCandidates, "0.11.0", "0.12.0"},
		{plugins.FeatureProfileCandidateMode, "0.12.0", "0.13.0"},
		{plugins.FeatureConnectorSubmissionConcurrency, "0.14.0", "0.15.0"},
		{plugins.FeatureConnectorAttachmentOnly, "0.14.0", "0.15.0"},
		{plugins.FeatureMultiPartSegments, "0.16.0", "0.17.0"},
		{plugins.FeatureConnectorOrderedRecords, "0.18.0", "0.19.0"},
		{plugins.FeatureMultimodalIngestion, "0.19.0", "0.20.0"},
		{plugins.FeatureDeepCandidatePools, "0.20.0", "0.21.0"},
		{plugins.FeatureRichRetrievalCandidates, "0.20.0", "0.21.0"},
		{plugins.FeatureDepictedPersons, "0.24.0", "0.25.0"},
		{plugins.FeatureCompanionAttachments, "0.25.0", "0.26.0"},
	} {
		t.Run(string(tc.feature), func(t *testing.T) {
			if got := plugins.FeatureSince(tc.feature); got != tc.since {
				t.Fatalf("introduced in %q, want %q", got, tc.since)
			}
			for _, version := range []string{tc.before, "invalid", "999.0.0"} {
				if plugins.ResolveAPI(version).Speaks(tc.feature) {
					t.Fatalf("API %q speaks feature before introduction or without support", version)
				}
			}
			pin := &plugins.Pin{Manifest: plugins.Manifest{Compatibility: plugins.Compatibility{PluginAPI: ">=" + tc.since + " <1.0.0"}}}
			if !plugins.ResolveAPI(tc.since).Speaks(tc.feature) || !pin.Speaks(tc.feature) {
				t.Fatalf("feature missing at introduction or from compatible pin")
			}
			if tc.before != "" {
				old := &plugins.Pin{Manifest: plugins.Manifest{Compatibility: plugins.Compatibility{PluginAPI: "=" + tc.before}}}
				if old.Speaks(tc.feature) {
					t.Fatalf("pin speaking %s enables newer feature", tc.before)
				}
			}
		})
	}
}

func TestManifestSupportsMultiPartSegmentsOnlyForStrictNewRanges(t *testing.T) {
	for _, tc := range []struct {
		name     string
		apiRange string
		want     bool
	}{
		{name: "new range", apiRange: ">=0.17.0 <0.18.0", want: true},
		{name: "old range", apiRange: ">=0.6.0 <0.17.0", want: false},
		{name: "wide range", apiRange: ">=0.6.0 <0.18.0", want: false},
		{name: "malformed range", apiRange: "not-a-range", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &plugins.Manifest{Compatibility: plugins.Compatibility{PluginAPI: tc.apiRange}}
			if got := m.SupportsMultiPartSegments(); got != tc.want {
				t.Fatalf("SupportsMultiPartSegments() = %v, want %v for %q", got, tc.want, tc.apiRange)
			}
		})
	}
}

// A gate that sends members older schemas reject holds only for a range that
// admits nothing before the feature: new true, old, wide and malformed false.
func TestManifestFeatureGatesOnlyForStrictNewRanges(t *testing.T) {
	for _, gate := range []struct {
		name     string
		newRange string
		old      string
		wide     string
		supports []func(*plugins.Manifest) bool
	}{
		{"multimodal ingestion", ">=0.20.0 <0.21.0", ">=0.6.0 <0.20.0", ">=0.6.0 <0.21.0",
			[]func(*plugins.Manifest) bool{(*plugins.Manifest).SupportsMultimodalIngestion}},
		{"0.21 retrieval", ">=0.21.0 <0.22.0", ">=0.7.0 <0.21.0", ">=0.7.0 <0.22.0",
			[]func(*plugins.Manifest) bool{(*plugins.Manifest).SupportsRichRetrievalCandidates, (*plugins.Manifest).SupportsDeepCandidatePools}},
		{"multimodal retrieval", ">=0.23.0 <0.24.0", ">=0.7.0 <0.23.0", ">=0.22.0 <0.24.0",
			[]func(*plugins.Manifest) bool{(*plugins.Manifest).SupportsMultimodalRetrieval, (*plugins.Manifest).SupportsMultimodalQuery}},
		{"depicted persons", ">=0.25.0 <0.26.0", ">=0.24.0 <0.25.0", ">=0.24.0 <0.26.0",
			[]func(*plugins.Manifest) bool{(*plugins.Manifest).SupportsDepictedPersons}},
	} {
		for apiRange, want := range map[string]bool{gate.newRange: true, gate.old: false, gate.wide: false, "not-a-range": false} {
			m := &plugins.Manifest{Compatibility: plugins.Compatibility{PluginAPI: apiRange}}
			for i, supports := range gate.supports {
				if got := supports(m); got != want {
					t.Errorf("%s gate %d = %v, want %v for %q", gate.name, i, got, want, apiRange)
				}
			}
		}
	}
}

func TestInheritedListenerManifestRequiresNewAPI(t *testing.T) {
	for _, tc := range []struct {
		name, apiRange, field string
		wantValid             bool
	}{
		{"legacy omission", ">=0.1.0 <0.2.0", "", true},
		{"old range", ">=0.28.0 <0.29.0", "  inherit_listener: true", false},
		{"old range with explicit false", ">=0.28.0 <0.29.0", "  inherit_listener: false", false},
		{"wide range", ">=0.28.0 <0.30.0", "  inherit_listener: true", false},
		{"new range", ">=0.29.0 <0.30.0", "  inherit_listener: true", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := plugins.Validate([]byte(fmt.Sprintf(`id: test.listener
version: 1.0.0
compatibility:
  engine: ">=0.1.0 <0.3.0"
  plugin_api: %q
contributions:
  normalizer:
    media_types: [text/markdown]
run:
  command: [plugin]
%s
`, tc.apiRange, tc.field)))
			if report.Valid != tc.wantValid {
				t.Fatalf("manifest valid = %v, want %v: %+v", report.Valid, tc.wantValid, report.Errors)
			}
			if !tc.wantValid && !slices.ContainsFunc(report.Errors, func(issue plugins.Issue) bool {
				return issue.Code == plugins.CodeIncompatiblePluginAPI && issue.Path == "/run/inherit_listener"
			}) {
				t.Fatalf("expected incompatible_plugin_api at /run/inherit_listener, got %+v", report.Errors)
			}
		})
	}
}
