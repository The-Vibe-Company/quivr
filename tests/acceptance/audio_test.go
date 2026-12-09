package acceptance

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAudioTranscriptSearchAndWithdrawal(t *testing.T) {
	space := os.Getenv("QUIVR_TEST_AUDIO_TRANSCRIBE")
	if os.Getenv("QUIVR_TEST_URL") == "" || space == "" {
		t.Skip("requires a stack pinned to audio-transcribe with the loopback transcription fixture")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	admin := os.Getenv("QUIVR_TEST_ADMIN")
	run := monitoringRun()
	corpus := request(t, "POST", "/v0/corpora", admin, map[string]any{
		"name": "Audio recordings", "idempotency_key": "audio-" + run,
	}, 201)["corpus_id"].(string)
	start := request(t, "GET", changesPath(corpus, "", 0), admin, nil, 200)["next_cursor"].(string)
	wav, err := os.ReadFile(filepath.Join("..", "..", "plugins", "audio-transcribe", "fixtures", "tone.wav"))
	if err != nil {
		t.Fatal(err)
	}
	const mediaType, namespace, recordKey = "audio/wav", "recordings", "tone.wav"
	blob := uploadBlob(t, admin, wav, mediaType)
	accepted := request(t, "POST", "/v0/records", admin, map[string]any{
		"idempotency_key": "audio-record-" + run,
		"source":          map[string]any{"corpus_id": corpus, "namespace": namespace, "record_key": recordKey},
		"content":         map[string]any{"kind": "blob", "blob_id": blob, "media_type": mediaType},
	}, 202)

	receipt := func(id string) map[string]any {
		return request(t, "GET", "/v0/ingestion-receipts/"+id, admin, nil, 200)
	}
	var ready map[string]any
	awaitAudio(t, ctx, "searchable transcript", func() bool {
		ready = receipt(accepted["receipt_id"].(string))
		availability, _ := ready["availability"].(map[string]any)
		if availability["state"] == "quarantined" {
			t.Fatalf("audio quarantined: %v", ready)
		}
		return availability["searchable"] == true
	})
	recordID, versionID := ready["record_id"].(string), ready["version_id"].(string)
	search := func(mode string) []any {
		return request(t, "POST", "/v0/search", admin, map[string]any{
			"query": "lantern", "corpus_ids": []string{corpus}, "mode": mode,
		}, 200)["items"].([]any)
	}
	hit := func(mode string) map[string]any {
		t.Helper()
		items := search(mode)
		if len(items) != 1 {
			t.Fatalf("%s search hits: %v", mode, items)
		}
		item := items[0].(map[string]any)
		if item["version_id"] != versionID || item["part_key"] != "body-1" {
			t.Fatalf("%s search did not retrieve the transcript Part: %v", mode, item)
		}
		return item
	}
	hit("lexical")

	version := request(t, "GET", "/v0/records/"+recordID+"/versions/"+versionID, admin, nil, 200)
	var source map[string]any
	for _, raw := range version["manifest"].(map[string]any)["parts"].([]any) {
		part := raw.(map[string]any)
		if part["role"] == "source" {
			source = part["content"].(map[string]any)
		}
	}
	if source["blob_id"] != blob || source["media_type"] != mediaType {
		t.Fatalf("preserved source: %v", source)
	}
	extensions, _ := version["extensions"].(map[string]any)
	transcript, _ := extensions["audio-transcribe.transcript"].(map[string]any)
	data, _ := transcript["data"].(map[string]any)
	if transcript["schema_version"] != "1" || data["duration_ms"] != float64(60) {
		t.Fatalf("published transcript extension: %v", transcript)
	}

	awaitAudio(t, ctx, "transcript enrichment", func() bool {
		events, next := drain(t, admin, corpus, start, 0)
		start = next
		return typed(events, "record.enrichment_available", recordID) > 0
	})
	hybrid := hit("hybrid")
	if hybrid["embedding_artifact_id"] == nil || hybrid["vector_space_id"] != space {
		t.Fatalf("hybrid result is missing the transcript embedding: %v", hybrid)
	}

	withdrawn := request(t, "POST", "/v0/records/withdrawals", admin,
		withdrawalCommand(corpus, "audio-withdraw-"+run, namespace, recordKey, "retraction"), 202)
	awaitAudio(t, ctx, "audio Tombstone", func() bool {
		resolved := receipt(withdrawn["receipt_id"].(string))
		if resolved["state"] != "resolved" {
			return false
		}
		if resolved["outcome"] != "withdrawal_applied" {
			t.Fatalf("withdrawal receipt: %v", resolved)
		}
		return true
	})
	for _, mode := range []string{"lexical", "hybrid"} {
		if items := search(mode); len(items) != 0 {
			t.Fatalf("%s results still contain withdrawn audio: %v", mode, items)
		}
	}
	if ctx.Err() != nil {
		t.Fatal("audio journey exceeded its 10s budget")
	}
}

func awaitAudio(t *testing.T, ctx context.Context, condition string, observed func() bool) {
	t.Helper()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for !observed() {
		select {
		case <-ctx.Done():
			t.Fatalf("audio journey timed out waiting for %s", condition)
		case <-ticker.C:
		}
	}
}
