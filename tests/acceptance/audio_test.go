package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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
	const namespace = "recordings"
	receipt := func(id string) map[string]any {
		return request(t, "GET", "/v0/ingestion-receipts/"+id, admin, nil, 200)
	}
	type recording struct {
		key, mediaType    string
		data              []byte
		blob, record, ver string
	}
	audio := []recording{{key: "tone.wav", mediaType: "audio/x-wav"}, {key: "tone.mp3", mediaType: "audio/mpeg"}}
	byRecord := make(map[string]*recording, len(audio))
	for i := range audio {
		a := &audio[i]
		var err error
		a.data, err = os.ReadFile(filepath.Join("..", "..", "plugins", "audio-transcribe", "fixtures", a.key))
		if err != nil {
			t.Fatal(err)
		}
		a.blob = uploadBlob(t, admin, a.data, a.mediaType)
		accepted := request(t, "POST", "/v0/records", admin, map[string]any{
			"idempotency_key": "audio-record-" + run + "-" + a.key,
			"source":          map[string]any{"corpus_id": corpus, "namespace": namespace, "record_key": a.key},
			"content":         map[string]any{"kind": "blob", "blob_id": a.blob, "media_type": a.mediaType},
		}, 202)
		awaitAudio(t, ctx, a.mediaType+" searchable transcript", func() bool {
			ready := receipt(accepted["receipt_id"].(string))
			availability, _ := ready["availability"].(map[string]any)
			if availability["state"] == "quarantined" {
				t.Fatalf("%s quarantined: %v", a.mediaType, ready)
			}
			if availability["searchable"] != true {
				return false
			}
			a.record, a.ver = ready["record_id"].(string), ready["version_id"].(string)
			return true
		})
		byRecord[a.record] = a

		version := request(t, "GET", "/v0/records/"+a.record+"/versions/"+a.ver, admin, nil, 200)
		var source map[string]any
		for _, raw := range version["manifest"].(map[string]any)["parts"].([]any) {
			part := raw.(map[string]any)
			if part["role"] == "source" {
				source = part["content"].(map[string]any)
			}
		}
		if source["blob_id"] != a.blob || source["media_type"] != a.mediaType {
			t.Fatalf("%s preserved source: %v", a.mediaType, source)
		}
		extensions, _ := version["extensions"].(map[string]any)
		transcript, _ := extensions["audio-transcribe.transcript"].(map[string]any)
		data, _ := transcript["data"].(map[string]any)
		if transcript["schema_version"] != "1" || data["duration_ms"] != float64(6200) {
			t.Fatalf("%s published transcript extension: %v", a.mediaType, transcript)
		}
	}

	catalog := request(t, "GET", "/v0/records?corpus_id="+corpus+"&modality=audio", admin, nil, 200)["items"].([]any)
	listed := make(map[string]bool, len(catalog))
	for _, raw := range catalog {
		record := raw.(map[string]any)
		id, _ := record["record_id"].(string)
		if listed[id] || byRecord[id] == nil || record["current_version_id"] != byRecord[id].ver {
			t.Fatalf("unexpected audio catalog record: %v", record)
		}
		listed[id] = true
	}
	if len(listed) != len(audio) {
		t.Fatalf("audio catalog listed %v, want both recordings", listed)
	}

	search := func(mode string) []any {
		return request(t, "POST", "/v0/search", admin, map[string]any{
			"query": "lantern", "corpus_ids": []string{corpus}, "mode": mode,
			"filter": map[string]any{"modalities": []string{"audio"}},
		}, 200)["items"].([]any)
	}
	checkHits := func(mode string, items []any) {
		t.Helper()
		seen := make(map[string]bool, len(items))
		for _, raw := range items {
			hit := raw.(map[string]any)
			id, _ := hit["record_id"].(string)
			a := byRecord[id]
			if a == nil || seen[id] || hit["version_id"] != a.ver || hit["part_key"] != "body-1" || hit["modality"] != "audio" {
				t.Fatalf("%s did not retrieve a distinct audio transcript: %v", mode, hit)
			}
			seen[id] = true
			temporal, _ := hit["temporal"].(map[string]any)
			media, _ := hit["media"].(map[string]any)
			contentPath := "/v0/records/" + a.record + "/versions/" + a.ver + "/parts/source/content"
			startMS, _ := temporal["start_ms"].(float64)
			endMS, _ := temporal["end_ms"].(float64)
			if temporal["unit"] != "milliseconds" || startMS < 0 || endMS <= startMS || endMS > 6200 ||
				media["modality"] != "audio" || media["media_type"] != a.mediaType ||
				media["content_path"] != contentPath || media["blob_id"] != a.blob || media["duration_ms"] != float64(6200) {
				t.Fatalf("%s hit is missing its playback window or preserved audio: %v", mode, hit)
			}
			if mode == "lexical" {
				excerpt := hit["excerpt"].(map[string]any)
				if !strings.Contains(excerpt["text"].(string), "lantern") || startMS <= 0 || endMS != 6200 {
					t.Fatalf("lexical hit missed the term or playback window after word 512: %v", hit)
				}
				assertAudioRange(t, ctx, admin, contentPath, a.mediaType, a.data)
			}
			if mode != "lexical" && (hit["embedding_artifact_id"] == nil || hit["vector_space_id"] != space) {
				t.Fatalf("%s result is missing the transcript embedding: %v", mode, hit)
			}
		}
		if len(seen) != len(audio) {
			t.Fatalf("%s search returned %v, want both recordings", mode, items)
		}
	}
	checkHits("lexical", search("lexical"))

	enriched := make(map[string]bool, len(audio))
	awaitAudio(t, ctx, "transcript enrichment", func() bool {
		events, next := drain(t, admin, corpus, start, 0)
		start = next
		for id := range byRecord {
			enriched[id] = enriched[id] || typed(events, "record.enrichment_available", id) > 0
		}
		for _, ready := range enriched {
			if !ready {
				return false
			}
		}
		return len(enriched) == len(audio)
	})
	checkHits("hybrid", search("hybrid"))
	checkHits("semantic", search("semantic"))

	for _, a := range audio {
		withdrawn := request(t, "POST", "/v0/records/withdrawals", admin,
			withdrawalCommand(corpus, "audio-withdraw-"+run+"-"+a.key, namespace, a.key, "retraction"), 202)
		awaitAudio(t, ctx, a.mediaType+" Tombstone", func() bool {
			resolved := receipt(withdrawn["receipt_id"].(string))
			if resolved["state"] != "resolved" {
				return false
			}
			if resolved["outcome"] != "withdrawal_applied" {
				t.Fatalf("withdrawal receipt: %v", resolved)
			}
			return true
		})
	}
	for _, mode := range []string{"lexical", "hybrid"} {
		if items := search(mode); len(items) != 0 {
			t.Fatalf("%s results still contain withdrawn audio: %v", mode, items)
		}
	}
	if ctx.Err() != nil {
		t.Fatal("audio journey exceeded its 10s budget")
	}
}

func assertAudioRange(t *testing.T, ctx context.Context, token, path, mediaType string, audio []byte) {
	t.Helper()
	capture := os.Getenv("QUIVR_TEST_AUDIO_STORAGE_CAPTURE")
	info, err := os.Stat(capture)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", os.Getenv("QUIVR_TEST_URL")+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	const window = "bytes=0-63"
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Range", window)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusPartialContent || res.Header.Get("Content-Disposition") != "inline" ||
		res.Header.Get("Content-Type") != mediaType || res.Header.Get("Content-Range") != fmt.Sprintf("bytes 0-63/%d", len(audio)) ||
		!bytes.Equal(body, audio[:64]) {
		t.Fatalf("%s range response: status=%d headers=%v body=%d bytes", mediaType, res.StatusCode, res.Header, len(body))
	}

	log, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	type get struct {
		Range  string
		Status int
		Bytes  int
	}
	dec := json.NewDecoder(bytes.NewReader(log[info.Size():]))
	var actual get
	err = dec.Decode(&actual)
	if err != nil || actual != (get{window, http.StatusPartialContent, 64}) {
		t.Fatalf("%s storage GET for the range: %s (%v)", mediaType, log[info.Size():], err)
	}
	if err := dec.Decode(&actual); err != io.EOF {
		t.Fatalf("%s extra storage activity during the range: %s (%v)", mediaType, log[info.Size():], err)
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
