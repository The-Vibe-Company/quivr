package postgres_test

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/plugins/devhost/fakeplugin"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/connectors"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/monitoring"
)

// acceptAll stands for a pinned subscription plugin at creation time.
type acceptAll struct{}

func (acceptAll) MaxBatch() int                                 { return 8 }
func (acceptAll) Validate(map[string]any, map[string]any) error { return nil }
func (acceptAll) Evaluate(context.Context, monitoring.Batch) ([]monitoring.Outcome, error) {
	return nil, monitoring.ErrEvaluatorUnavailable
}

// TestClaimRelatedGroupsOneVersionAndEvaluator proves the batching claim: it
// leases the other due intents of the same Record Version whose Subscription
// Version pins the same evaluator, never the first intent, another Version,
// another evaluator or an intent already leased; and it reads the metadata a
// rule may test.
func TestClaimRelatedGroupsOneVersionAndEvaluator(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	run := fmt.Sprint(time.Now().UnixNano())
	org := "adapter-batch-" + run
	scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write", "content:write", "content:read", "monitoring:read", "monitoring:write"}, Corpora: []string{"*"}}
	a, _, err := corpus.Service{Store: postgres.Store{Pool: pool}}.Create(ctx, scope, corpus.CreateInput{Key: "a", Name: "A"})
	if err != nil {
		t.Fatal(err)
	}
	store := contentStores(pool)
	contents := content.Service{Submissions: store, Receipts: store, RecordStore: store, Versions: store, Materialization: store, Baseline: store}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `UPDATE evaluation_intents SET state='done',outcome='test_cleanup' WHERE organization=$1 AND state='pending'`, org)
	})
	publish := func(cmd content.Command) (string, string) {
		t.Helper()
		r, err := contents.Accept(ctx, scope, cmd)
		if err != nil {
			t.Fatal(err)
		}
		work, _, err := store.Work(ctx, org, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err = store.Publish(ctx, work, publication(content.Blob{Key: "fixture/" + cmd.Key, SHA256: "text-" + run + cmd.Key, Size: 10}, content.Blob{Key: "fixture/m-" + cmd.Key, SHA256: "manifest-" + run + cmd.Key, Size: 2})); err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `UPDATE ingestion_outbox SET dispatched=true WHERE organization=$1`, org); err != nil {
			t.Fatal(err)
		}
		return work.RecordID, work.VersionID
	}
	trigger := func(corpusID, recordID, versionID string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `WITH s AS (UPDATE organization_journals SET last_sequence=last_sequence+1 WHERE organization=$1 RETURNING last_sequence)
INSERT INTO change_events(organization,sequence,event_id,corpus_id,event_type,resource_type,resource_id,record_version_id) SELECT $1,s.last_sequence,$2||s.last_sequence,$3,'record.retrieval_ready','record',$4,$5 FROM s`, org, "event_batch_"+run+"_", corpusID, recordID, versionID); err != nil {
			t.Fatal(err)
		}
	}

	evaluators := fakeplugin.FixtureEvaluators()
	evaluators["acme.alerts@0.1.0"] = acceptAll{}
	service := monitoring.Service{Evaluators: evaluators, Store: store, Corpora: store, Destinations: map[string]monitoring.Destination{"dest": {Organization: org}}}
	q, err := service.CreateSavedQuery(ctx, scope, monitoring.SavedQueryInput{Key: "q", Name: "Q", Definition: monitoring.Definition{CorpusIDs: []string{a.ID}, Expression: map[string]any{"text": "strike"}, RetrievalProfile: "default", TemporalPolicy: "from_activation"}})
	if err != nil {
		t.Fatal(err)
	}
	subscribe := func(key string, evaluator monitoring.Evaluator) string {
		t.Helper()
		s, err := service.CreateSubscription(ctx, scope, monitoring.SubscriptionInput{Key: key, Name: key, SavedQueryID: q.ID, SavedQueryVersionID: q.Current.VersionID, Evaluator: evaluator, DestinationID: "dest"})
		if err != nil {
			t.Fatal(err)
		}
		return s.Current.VersionID
	}
	alerts := monitoring.Evaluator{PluginID: "acme.alerts", Version: "0.1.0", Configuration: map[string]any{}}
	fixture := monitoring.Evaluator{PluginID: fakeplugin.FixtureEvaluator, Version: fakeplugin.FixtureEvaluatorVersion, Configuration: map[string]any{}}
	alertVersions := []string{subscribe("a1", alerts), subscribe("a2", alerts), subscribe("a3", alerts)}
	subscribe("f1", fixture)

	source := content.Source{CorpusID: a.ID, Namespace: "wire", RecordKey: "story-" + run}
	record, version := publish(content.Command{Key: "client-" + run, Source: source, Position: "42", Content: content.Text{Kind: "text", Text: "Harbour strike"},
		Provenance: map[string]any{"producer": "newsdesk", "producer_version": "2"}})
	otherRecord, otherVersion := publish(content.Command{Key: "other-" + run, Source: content.Source{CorpusID: a.ID, Namespace: "wire", RecordKey: "other-" + run}, Content: content.Text{Kind: "text", Text: "Other"}})
	trigger(a.ID, record, version)
	trigger(a.ID, otherRecord, otherVersion)
	evaluation := postgres.EvaluationStore{Pool: store.Pool}
	for i := 0; i < 20; i++ {
		n, err := evaluation.FanOut(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}

	var first monitoring.Intent
	if err := pool.QueryRow(ctx, `SELECT kind,organization,subscription_id,subscription_version_id,sequence,corpus_id,record_id,record_version_id,attempts FROM evaluation_intents
WHERE organization=$1 AND record_version_id=$2 AND subscription_version_id=$3`, org, version, alertVersions[0]).Scan(
		&first.Kind, &first.Organization, &first.SubscriptionID, &first.SubscriptionVersionID, &first.Sequence, &first.CorpusID, &first.RecordID, &first.VersionID, &first.Attempts); err != nil {
		t.Fatal(err)
	}
	related, err := evaluation.ClaimRelated(ctx, first, alerts, 10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, in := range related {
		if in.VersionID != version || in.Kind != monitoring.IntentEvaluation {
			t.Fatalf("claimed another Version or kind: %+v", in)
		}
		got = append(got, in.SubscriptionVersionID)
	}
	sort.Strings(got)
	want := append([]string(nil), alertVersions[1:]...)
	sort.Strings(want)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("related %v, want %v (same evaluator only, first excluded)", got, want)
	}
	if again, err := evaluation.ClaimRelated(ctx, first, alerts, 10, time.Minute); err != nil || len(again) != 0 {
		t.Fatalf("leased intents claimed again: %v %v", again, err)
	}
	if limited, err := evaluation.ClaimRelated(ctx, first, fixture, 0, time.Minute); err != nil || len(limited) != 0 {
		t.Fatalf("zero limit: %v %v", limited, err)
	}

	metadata, err := evaluation.RecordMetadata(ctx, org, record, version)
	if err != nil {
		t.Fatal(err)
	}
	if metadata.Source != (monitoring.SourceIdentity{Namespace: "wire", RecordKey: source.RecordKey, Position: "42"}) || metadata.AcceptedAt.IsZero() ||
		metadata.Provenance.Origin != monitoring.OriginClient || metadata.Provenance.Producer != "newsdesk" || metadata.Provenance.Connector != nil {
		t.Fatalf("client metadata %+v", metadata)
	}
	// A revision accepted under the Connector Instance key family is connector-originated.
	connRecord, connVersion := publish(content.Command{Key: connectors.KeyPrefix + run, Source: content.Source{CorpusID: a.ID, Namespace: "feed", RecordKey: "item-" + run}, Content: content.Text{Kind: "text", Text: "Feed item"},
		Extensions: content.Extensions{"example.editorial": {SchemaVersion: "1", Data: map[string]any{"author": "Jane Doe"}}},
		Provenance: map[string]any{"producer": "conn_1", "producer_version": "rss/1"}})
	metadata, err = evaluation.RecordMetadata(ctx, org, connRecord, connVersion)
	if err != nil {
		t.Fatal(err)
	}
	if metadata.Provenance.Origin != monitoring.OriginConnector || metadata.Provenance.Connector == nil || *metadata.Provenance.Connector != (monitoring.ConnectorOrigin{InstanceID: "conn_1", Kind: "rss"}) {
		t.Fatalf("connector metadata %+v", metadata.Provenance)
	}
	editorial, _ := metadata.Extensions["example.editorial"].(map[string]any)
	if data, _ := editorial["data"].(map[string]any); data["author"] != "Jane Doe" {
		t.Fatalf("extensions %+v", metadata.Extensions)
	}
}

// TestConcurrentClaimsTakeOneArticleOnce races many workers' claims on one
// Record Version with several due intents: at most one claim may win it, so
// its Subscriptions are decided in one batch by the winner (ClaimRelated)
// and never split between workers' plugin calls.
func TestConcurrentClaimsTakeOneArticleOnce(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	run := fmt.Sprint(time.Now().UnixNano())
	org := "adapter-claim-race-" + run
	scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write", "content:write", "content:read", "monitoring:read", "monitoring:write"}, Corpora: []string{"*"}}
	a, _, err := corpus.Service{Store: postgres.Store{Pool: pool}}.Create(ctx, scope, corpus.CreateInput{Key: "a", Name: "A"})
	if err != nil {
		t.Fatal(err)
	}
	store := contentStores(pool)
	contents := content.Service{Submissions: store, Receipts: store, RecordStore: store, Versions: store, Materialization: store, Baseline: store}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `UPDATE evaluation_intents SET state='done',outcome='test_cleanup' WHERE organization=$1 AND state='pending'`, org)
	})
	r, err := contents.Accept(ctx, scope, content.Command{Key: "race-" + run, Source: content.Source{CorpusID: a.ID, Namespace: "wire", RecordKey: "race-" + run}, Content: content.Text{Kind: "text", Text: "Harbour strike"}})
	if err != nil {
		t.Fatal(err)
	}
	work, _, err := store.Work(ctx, org, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Publish(ctx, work, publication(content.Blob{Key: "fixture/race-" + run, SHA256: "text-race-" + run, Size: 10}, content.Blob{Key: "fixture/m-race-" + run, SHA256: "manifest-race-" + run, Size: 2})); err != nil {
		t.Fatal(err)
	}
	evaluators := fakeplugin.FixtureEvaluators()
	evaluators["acme.alerts@0.1.0"] = acceptAll{}
	service := monitoring.Service{Evaluators: evaluators, Store: store, Corpora: store, Destinations: map[string]monitoring.Destination{"dest": {Organization: org}}}
	q, err := service.CreateSavedQuery(ctx, scope, monitoring.SavedQueryInput{Key: "q", Name: "Q", Definition: monitoring.Definition{CorpusIDs: []string{a.ID}, Expression: map[string]any{"text": "strike"}, RetrievalProfile: "default", TemporalPolicy: "from_activation"}})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		if _, err = service.CreateSubscription(ctx, scope, monitoring.SubscriptionInput{Key: fmt.Sprint("s", i), Name: fmt.Sprint("S", i), SavedQueryID: q.ID, SavedQueryVersionID: q.Current.VersionID,
			Evaluator: monitoring.Evaluator{PluginID: "acme.alerts", Version: "0.1.0", Configuration: map[string]any{}}, DestinationID: "dest"}); err != nil {
			t.Fatal(err)
		}
	}
	// Six due intents of one Record Version, as a fan-out writes them.
	if _, err = pool.Exec(ctx, `INSERT INTO evaluation_intents(organization,subscription_version_id,sequence,subscription_id,corpus_id,record_id,record_version_id,kind)
SELECT $1,v.id,1,v.subscription_id,$2,$3,$4,'evaluation' FROM subscription_versions v WHERE v.organization=$1`, org, a.ID, work.RecordID, work.VersionID); err != nil {
		t.Fatal(err)
	}
	evaluation := postgres.EvaluationStore{Pool: store.Pool}
	const workers, rounds = 8, 40
	for round := 0; round < rounds; round++ {
		// Due before any other test's work, so the claims race for this Version.
		if _, err = pool.Exec(ctx, `UPDATE evaluation_intents SET lease_until='-infinity',available_at='2000-01-01' WHERE organization=$1`, org); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		won := make(chan monitoring.Intent, workers)
		failed := make(chan error, workers)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				in, err := evaluation.Claim(ctx, time.Minute)
				switch {
				case err != nil && err != monitoring.ErrNoWork:
					failed <- err
				case err == nil && in.Organization == org:
					won <- in
				}
			}()
		}
		close(start)
		wg.Wait()
		close(won)
		close(failed)
		for err := range failed {
			t.Fatal(err)
		}
		var claimed []string
		for in := range won {
			claimed = append(claimed, in.SubscriptionVersionID)
		}
		if len(claimed) != 1 {
			t.Fatalf("round %d: %d workers claimed the same Record Version (%v); want exactly one", round, len(claimed), claimed)
		}
	}
}

// TestEvaluationStoreBatchTargetsAndCompletions proves Targets, CompleteIntents
// and CommitNoMatches against real PostgreSQL: Targets matches Target in input
// order (including missing, disabled and decided states), CompleteIntents keeps
// record_versions.evaluated_at unset while a not_ready intent remains, and
// CommitNoMatches completes plain negatives in one transaction while still
// emitting match.no_longer_matches for corrections with a prior Match.
func TestEvaluationStoreBatchTargetsAndCompletions(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool := adapterPool(t, ctx)
	run := fmt.Sprint(time.Now().UnixNano())
	org := "adapter-eval-batch-" + run
	scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write", "content:write", "content:read", "monitoring:read", "monitoring:write"}, Corpora: []string{"*"}}
	a, _, err := corpus.Service{Store: postgres.Store{Pool: pool}}.Create(ctx, scope, corpus.CreateInput{Key: "a", Name: "A"})
	if err != nil {
		t.Fatal(err)
	}
	store := contentStores(pool)
	contents := content.Service{Submissions: store, Receipts: store, RecordStore: store, Versions: store, Materialization: store, Baseline: store}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `UPDATE evaluation_intents SET state='done',outcome='test_cleanup' WHERE organization=$1 AND state='pending'`, org)
	})
	publish := func(key, recordKey, body string) (string, string) {
		t.Helper()
		cmd := content.Command{Key: key, Source: content.Source{CorpusID: a.ID, Namespace: "wire", RecordKey: recordKey}, Content: content.Text{Kind: "text", Text: body}}
		r, err := contents.Accept(ctx, scope, cmd)
		if err != nil {
			t.Fatal(err)
		}
		work, _, err := store.Work(ctx, org, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err = store.Publish(ctx, work, publication(content.Blob{Key: "fixture/" + key, SHA256: "text-" + run + key, Size: 10}, content.Blob{Key: "fixture/m-" + key, SHA256: "manifest-" + run + key, Size: 2})); err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `UPDATE ingestion_outbox SET dispatched=true WHERE organization=$1`, org); err != nil {
			t.Fatal(err)
		}
		v := content.Version{ID: work.VersionID, RecordID: work.RecordID, Manifest: content.ManifestFor(cmd)}
		seg := wholeBodySegmentation(org, v)
		if err = contents.SaveSegmentation(ctx, org, v, seg); err != nil {
			t.Fatal(err)
		}
		generation, err := store.Generation(ctx, org, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err = contents.Promote(ctx, org, seg, generation); err != nil {
			t.Fatal(err)
		}
		return work.RecordID, work.VersionID
	}

	evaluators := fakeplugin.FixtureEvaluators()
	evaluators["acme.alerts@0.1.0"] = acceptAll{}
	service := monitoring.Service{Evaluators: evaluators, Store: store, Corpora: store, Destinations: map[string]monitoring.Destination{"dest": {Organization: org}}}
	q, err := service.CreateSavedQuery(ctx, scope, monitoring.SavedQueryInput{Key: "q", Name: "Q", Definition: monitoring.Definition{CorpusIDs: []string{a.ID}, Expression: map[string]any{"text": "strike"}, RetrievalProfile: "default", TemporalPolicy: "from_activation"}})
	if err != nil {
		t.Fatal(err)
	}
	alerts := monitoring.Evaluator{PluginID: "acme.alerts", Version: "0.1.0", Configuration: map[string]any{}}
	subscribe := func(key string) monitoring.Subscription {
		t.Helper()
		s, err := service.CreateSubscription(ctx, scope, monitoring.SubscriptionInput{Key: key, Name: key, SavedQueryID: q.ID, SavedQueryVersionID: q.Current.VersionID, Evaluator: alerts, DestinationID: "dest"})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	subPlain1 := subscribe("plain1")
	subPlain2 := subscribe("plain2")
	subCorrected := subscribe("corrected")
	subDisabled := subscribe("disabled")

	// Version 1: commit a positive Match for subCorrected so Version 2 is a correction.
	recID, v1 := publish("v1-"+run, "story-"+run, "Harbour strike")
	evaluation := postgres.EvaluationStore{Pool: store.Pool}
	for i := 0; i < 20; i++ {
		n, err := evaluation.FanOut(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	loadIntent := func(versionID, subVersionID string) monitoring.Intent {
		t.Helper()
		var in monitoring.Intent
		if err := pool.QueryRow(ctx, `SELECT kind,organization,subscription_id,subscription_version_id,sequence,corpus_id,record_id,record_version_id,attempts FROM evaluation_intents
WHERE organization=$1 AND record_version_id=$2 AND subscription_version_id=$3`, org, versionID, subVersionID).Scan(
			&in.Kind, &in.Organization, &in.SubscriptionID, &in.SubscriptionVersionID, &in.Sequence, &in.CorpusID, &in.RecordID, &in.VersionID, &in.Attempts); err != nil {
			t.Fatal(err)
		}
		return in
	}
	v1Corr := loadIntent(v1, subCorrected.Current.VersionID)
	if outcome, err := evaluation.CommitMatch(ctx, v1Corr, monitoring.MatchEvidence{Evaluator: alerts, Explanation: "matched v1"}); err != nil || outcome != monitoring.OutcomeMatched {
		t.Fatalf("v1 match: outcome=%s err=%v", outcome, err)
	}
	// Disable subDisabled after v1, before v2 evaluation.
	if _, err := service.DisableSubscription(ctx, scope, "disable-"+run, subDisabled.ID); err != nil {
		t.Fatal(err)
	}

	// Version 2 (correction): fan out and verify Targets + CompleteIntents + CommitNoMatches.
	_, v2 := publish("v2-"+run, "story-"+run, "Calm weather")
	for i := 0; i < 20; i++ {
		n, err := evaluation.FanOut(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	in1 := loadIntent(v2, subPlain1.Current.VersionID)
	in2 := loadIntent(v2, subPlain2.Current.VersionID)
	inCorr := loadIntent(v2, subCorrected.Current.VersionID)
	inMissing := monitoring.Intent{Organization: org, SubscriptionID: "missing", SubscriptionVersionID: "missing-sv", Sequence: in1.Sequence, CorpusID: a.ID, RecordID: recID, VersionID: v2}
	inDis := monitoring.Intent{Organization: org, SubscriptionID: subDisabled.ID, SubscriptionVersionID: subDisabled.Current.VersionID, Sequence: in1.Sequence, CorpusID: a.ID, RecordID: recID, VersionID: v2}

	results, err := evaluation.Targets(ctx, []monitoring.Intent{in1, inMissing, inDis, inCorr})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 4 || !results[0].Found || !results[0].Target.Enabled || results[1].Found || !results[2].Found || results[2].Target.Enabled || !results[3].Found || !results[3].Target.Enabled {
		t.Fatalf("Targets unexpected: %+v", results)
	}
	single, err := evaluation.Target(ctx, in1)
	if err != nil {
		t.Fatal(err)
	}
	if results[0].Target.Enriched != single.Enriched || results[0].Target.Decided != single.Decided || results[0].Target.Subscription.VersionID != single.Subscription.VersionID {
		t.Fatalf("Targets[0] %+v differs from Target %+v", results[0].Target, single)
	}

	// Complete in1 as no_match and in2 as not_ready in one CompleteIntents call:
	// record_versions.evaluated_at must stay NULL because in2 is not_ready and inCorr is pending.
	if err := evaluation.CompleteIntents(ctx, []monitoring.IntentCompletion{
		{Intent: in1, Outcome: monitoring.OutcomeNoMatch},
		{Intent: in2, Outcome: monitoring.OutcomeNotReady},
	}); err != nil {
		t.Fatal(err)
	}
	var evalAt *time.Time
	if err := pool.QueryRow(ctx, `SELECT evaluated_at FROM record_versions WHERE organization=$1 AND id=$2`, org, v2).Scan(&evalAt); err != nil {
		t.Fatal(err)
	}
	if evalAt != nil {
		t.Fatalf("evaluated_at set prematurely while not_ready and pending intents remain: %v", evalAt)
	}

	// Simulate an enrichment retry intent for subPlain2 (same Version, higher sequence),
	// then resolve both it (plain no_match) and inCorr (prior match -> no_longer_matches) in CommitNoMatches.
	in2Retry := in2
	in2Retry.Sequence = in2.Sequence + 100
	if _, err := pool.Exec(ctx, `INSERT INTO evaluation_intents(organization,subscription_version_id,sequence,subscription_id,corpus_id,record_id,record_version_id,kind) VALUES($1,$2,$3,$4,$5,$6,$7,'evaluation')`,
		org, in2Retry.SubscriptionVersionID, in2Retry.Sequence, in2Retry.SubscriptionID, a.ID, recID, v2); err != nil {
		t.Fatal(err)
	}
	outcomes, err := evaluation.CommitNoMatches(ctx, []monitoring.Intent{in2Retry, inCorr})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(outcomes) != fmt.Sprint([]string{monitoring.OutcomeNoMatch, monitoring.OutcomeNoLongerMatches}) {
		t.Fatalf("CommitNoMatches outcomes=%v, want [no_match no_longer_matches]", outcomes)
	}
	if err := pool.QueryRow(ctx, `SELECT evaluated_at FROM record_versions WHERE organization=$1 AND id=$2`, org, v2).Scan(&evalAt); err != nil {
		t.Fatal(err)
	}
	if evalAt == nil {
		t.Fatal("evaluated_at not recorded after all intents settled")
	}
	var notices int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM monitoring_notices WHERE organization=$1 AND record_id=$2 AND kind=$3`, org, recID, monitoring.NoticeNoLongerMatches).Scan(&notices); err != nil {
		t.Fatal(err)
	}
	if notices != 1 {
		t.Fatalf("no_longer_matches notices=%d, want 1", notices)
	}
}
