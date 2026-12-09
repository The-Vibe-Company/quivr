package plugin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// imageRig records every image request on synctest's virtual clock. refuse
// answers 413 to any request whose body contains it.
type imageRig struct {
	ing    *ingester
	refuse string

	mu       sync.Mutex
	sizes    []int
	priority []string
	mixed    bool // a request carried both pure and joint image items
}

func newImageRig(t *testing.T, waitMS int) *imageRig {
	t.Helper()
	rig := &imageRig{}
	c, err := parseConfiguration([]byte(fmt.Sprintf(`{"format":"openai","base_url":"http://embeddings.invalid","auth":"bearer","model":"m","dimensions":8,"enable_images":true,"emit_joint_image_vector":true,"batch_wait_ms":%d}`, waitMS)))
	if err != nil {
		t.Fatal(err)
	}
	rig.ing = newIngester(c, "key", slog.New(slog.DiscardHandler))
	rig.ing.provider.client = &http.Client{Transport: roundTripFunc(rig.roundTrip)}
	rig.ing.documents.provider.client = rig.ing.provider.client // the text batcher keeps its own copy
	return rig
}

func (r *imageRig) roundTrip(req *http.Request) (*http.Response, error) {
	var body struct {
		Input []json.RawMessage `json:"input"`
	}
	raw, _ := io.ReadAll(req.Body)
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	images, joint := 0, 0
	for _, item := range body.Input {
		if item[0] == '{' {
			images++
			if bytes.Contains(item, []byte(`"text"`)) {
				joint++
			}
		}
	}
	r.mu.Lock()
	if images > 0 {
		r.sizes = append(r.sizes, images)
	}
	r.mixed = r.mixed || joint > 0 && joint < images
	r.priority = append(r.priority, req.Header.Get("X-Quivr-Priority"))
	r.mu.Unlock()
	if r.refuse != "" && bytes.Contains(raw, []byte(r.refuse)) {
		return &http.Response{StatusCode: http.StatusRequestEntityTooLarge, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
	}
	data := make([]map[string]any, len(body.Input))
	for n := range body.Input {
		vector := make([]float32, 8)
		vector[n%8] = 1
		data[n] = map[string]any{"index": n, "embedding": vector}
	}
	encoded, _ := json.Marshal(map[string]any{"data": data})
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(encoded)), Request: req}, nil
}

func (r *imageRig) callSizes() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.sizes)
}

// version is a Version of org with the given number of distinct photos; with
// a caption it also asks for one joint image+text vector per photo.
func (r *imageRig) version(t *testing.T, org, name string, photos int, caption bool) *quivrplugin.IngestRequest {
	t.Helper()
	c := r.ing.config
	req := ingestRequest(c, "", true)
	req.OrganizationID, req.InvocationID = org, name
	if caption {
		req.Parts = []quivrplugin.IngestPart{{Key: "caption", Role: "caption", Text: "Boats in the harbour " + name}}
	} else {
		req.Parts = nil
	}
	for n := range photos {
		req.BlobParts = append(req.BlobParts, fileBlob(t, fmt.Sprintf("%s-%d", name, n), "image/jpeg", []byte(fmt.Sprintf("jpeg %s %s %d", org, name, n))))
	}
	return req
}

func (r *imageRig) embed(t *testing.T, reqs ...*quivrplugin.IngestRequest) []error {
	return r.embedOnLanes(t, nil, reqs...)
}

func (r *imageRig) embedOnLanes(t *testing.T, lanes []string, reqs ...*quivrplugin.IngestRequest) []error {
	t.Helper()
	// Hold admission until every Version has submitted. This exercises queued
	// work deterministically, independent of which Version finishes its read first.
	gate := r.ing.provider.gate
	for range gate.maxLimit {
		if err := gate.acquire(context.Background(), "document"); err != nil {
			t.Fatal(err)
		}
	}
	errs := make([]error, len(reqs))
	var wg sync.WaitGroup
	for n, req := range reqs {
		ctx := context.Background()
		if lanes != nil {
			ctx = withLane(ctx, lanes[n])
		}
		wg.Go(func() { _, errs[n] = r.ing.SegmentAndEmbed(ctx, req) })
	}
	synctest.Wait()
	for range gate.maxLimit {
		gate.release()
	}
	wg.Wait()
	return errs
}

func TestImageBatcherDispatchesIdleWithoutDelay(t *testing.T) {
	for _, lane := range []string{laneLive, laneBulk} {
		t.Run(lane, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rig := newImageRig(t, 25)
				req := rig.version(t, "org", "photo", 1, false)
				start := time.Now()
				if _, err := rig.ing.SegmentAndEmbed(withLane(t.Context(), lane), req); err != nil {
					t.Fatal(err)
				}
				if elapsed := time.Since(start); elapsed != 0 {
					t.Fatalf("idle image waited %v for dispatch on %s", elapsed, lane)
				}
			})
		})
	}
}

func TestImageBatcherDispatchesQueuedRequestsWhenPreparationFinishes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := newImageRig(t, 25)
		b := rig.ing.images
		key := imageBatchKey{organization: "org", lane: laneBulk}
		keys := map[imageBatchKey]struct{}{key: {}}
		b.beginPreparation(keys)
		b.beginPreparation(keys)
		inputs := []imageInput{{mediaType: "image/jpeg", data: []byte("photo")}}
		var results []<-chan imageResult
		for _, invocation := range []string{"first", "second"} {
			result, err := b.submit(t.Context(), key, inputs, int64(len(inputs[0].data)), invocation)
			if err != nil {
				t.Fatal(err)
			}
			results = append(results, result)
		}
		b.finishPreparation(keys)
		synctest.Wait()
		if got := rig.callSizes(); len(got) != 0 {
			t.Fatalf("sent image requests of sizes %v with preparation still in flight", got)
		}
		start := time.Now()
		b.finishPreparation(keys)
		for _, result := range results {
			if out := <-result; out.err != nil || len(out.vectors) != 1 {
				t.Fatalf("queued image got %d vectors (%v), want one vector", len(out.vectors), out.err)
			}
		}
		if got, elapsed := rig.callSizes(), time.Since(start); !slices.Equal(got, []int{2}) || elapsed != 0 {
			t.Fatalf("sent image requests of sizes %v after %v, want one immediate request of size 2", got, elapsed)
		}
	})
}

type panicOnBlobReadContext struct{ context.Context }

func (panicOnBlobReadContext) Err() error { panic("blob read interrupted") }

func TestImagePreparationRecoversAfterBlobReadPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := newImageRig(t, 25)
		req := rig.version(t, "org", "photo", 1, false)
		func() {
			defer func() {
				if got := recover(); got != "blob read interrupted" {
					t.Fatalf("recovered %v, want the blob read panic", got)
				}
			}()
			rig.ing.embedImageSpecs(panicOnBlobReadContext{t.Context()}, req, []imageSegmentSpec{{bp: req.BlobParts[0]}})
		}()

		start := time.Now()
		if _, err := rig.ing.SegmentAndEmbed(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("the next bulk image waited %v after a recovered panic, want immediate dispatch", elapsed)
		}
	})
}

// Protects cross-Version image batching: concurrent Versions of one
// Organization share requests up to maxImagesPerRequest images, Organizations
// and pure/joint kinds never share one, and BatchWaitMS == 0 sends each
// Version's images on its own.
func TestImageBatcherCoalescesAcrossVersions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		waitMS int
		build  func(t *testing.T, r *imageRig) []*quivrplugin.IngestRequest
		want   []int
	}{
		{"single photos share one request", 25, func(t *testing.T, r *imageRig) []*quivrplugin.IngestRequest {
			return []*quivrplugin.IngestRequest{r.version(t, "org", "a", 1, false), r.version(t, "org", "b", 1, false), r.version(t, "org", "c", 1, false)}
		}, []int{3}},
		{"at most 32 images per request", 25, func(t *testing.T, r *imageRig) []*quivrplugin.IngestRequest {
			var reqs []*quivrplugin.IngestRequest
			for n := range 17 {
				reqs = append(reqs, r.version(t, "org", fmt.Sprint(n), 2, false))
			}
			return reqs
		}, []int{2, 32}},
		{"32 single photos share one request", 25, func(t *testing.T, r *imageRig) []*quivrplugin.IngestRequest {
			var reqs []*quivrplugin.IngestRequest
			for n := range 32 {
				reqs = append(reqs, r.version(t, "org", fmt.Sprint(n), 1, false))
			}
			return reqs
		}, []int{32}},
		{"organizations are isolated", 25, func(t *testing.T, r *imageRig) []*quivrplugin.IngestRequest {
			return []*quivrplugin.IngestRequest{r.version(t, "org", "a", 1, false), r.version(t, "other", "b", 1, false)}
		}, []int{1, 1}},
		{"pure and joint inputs are separate requests", 25, func(t *testing.T, r *imageRig) []*quivrplugin.IngestRequest {
			return []*quivrplugin.IngestRequest{r.version(t, "org", "a", 1, true), r.version(t, "org", "b", 1, true), r.version(t, "org", "c", 1, true)}
		}, []int{3, 3}},
		{"batching disabled", 0, func(t *testing.T, r *imageRig) []*quivrplugin.IngestRequest {
			return []*quivrplugin.IngestRequest{r.version(t, "org", "a", 1, false), r.version(t, "org", "b", 1, false)}
		}, []int{1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rig := newImageRig(t, tc.waitMS)
				for _, err := range rig.embed(t, tc.build(t, rig)...) {
					if err != nil {
						t.Fatal(err)
					}
				}
				got := rig.callSizes()
				slices.Sort(got)
				if !slices.Equal(got, tc.want) || rig.mixed {
					t.Fatalf("image requests of %v images (mixed kinds: %t), want %v", got, rig.mixed, tc.want)
				}
				for _, p := range rig.priority {
					if p != "bulk" {
						t.Fatalf("document image request sent priority %q, want bulk", p)
					}
				}
			})
		})
	}
}

// Protects refusal isolation: a Version whose image the service refuses does
// not fail the other Versions that shared its request.
func TestImageBatcherIsolatesARefusedVersion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := newImageRig(t, 25)
		reqs := []*quivrplugin.IngestRequest{rig.version(t, "org", "a", 1, false), rig.version(t, "org", "deny", 1, false), rig.version(t, "org", "c", 1, false)}
		rig.refuse = base64.StdEncoding.EncodeToString([]byte("jpeg org deny 0"))
		errs := rig.embed(t, reqs...)
		var refusal *quivrplugin.IngestError
		if errs[0] != nil || errs[2] != nil || !errors.As(errs[1], &refusal) || refusal.Retryable {
			t.Fatalf("errors %v, want only the refused Version to fail terminally", errs)
		}
		if got := rig.callSizes(); got[0] != 3 {
			t.Fatalf("image requests %v, want the shared request of 3 first", got)
		}
	})
}

// Protects lane isolation: a live upload's photo is sent on the live lane and
// never shares a request with bulk photos of the same Organization.
func TestImageBatcherSeparatesLanes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := newImageRig(t, 25)
		reqs := []*quivrplugin.IngestRequest{rig.version(t, "org", "live", 1, false), rig.version(t, "org", "bulk-a", 1, false), rig.version(t, "org", "bulk-b", 1, false)}
		lanes := []string{laneLive, laneBulk, laneBulk}
		for _, err := range rig.embedOnLanes(t, lanes, reqs...) {
			if err != nil {
				t.Fatal(err)
			}
		}
		rig.mu.Lock()
		defer rig.mu.Unlock()
		got := map[string]int{}
		for n, p := range rig.priority {
			got[p] += rig.sizes[n]
		}
		if len(rig.sizes) != 2 || got[laneLive] != 1 || got[laneBulk] != 2 {
			t.Fatalf("requests of %v images on lanes %q, want 1 live and 2 bulk images in separate requests", rig.sizes, rig.priority)
		}
	})
}

// Protects the image request bound: the largest request the batcher can form,
// 32 joint inputs filling maxImageRequestBytes with the longest joint text,
// every rune of it escaped, stays inside the service's 16 MiB body limit.
func TestImageRequestBodyFitsServiceLimit(t *testing.T) {
	c, err := parseConfiguration([]byte(`{"format":"openai","base_url":"http://embeddings.invalid","auth":"bearer","model":"` + strings.Repeat("m", 256) + `","dimensions":8,"enable_images":true,"emit_joint_image_vector":true,"image_max_edge":1024,"encoding_format":"base64"}`))
	if err != nil {
		t.Fatal(err)
	}
	escaped := "<" // json.Marshal writes it as six bytes
	text := "title: " + strings.Repeat(escaped, maxJointTitleRunes) + " | text: " + strings.Repeat(escaped, maxJointEditorialRunes) + " <|image|>"
	images := make([]imageInput, maxImagesPerRequest)
	left := int64(maxImageRequestBytes)
	for n := range images {
		// Sizes of 1 mod 3 maximise base64 padding.
		size := min(left/int64(len(images)-n)/3*3+1, left)
		left -= size
		images[n] = imageInput{mediaType: "image/jpeg", data: make([]byte, size), text: text}
	}
	if left != 0 {
		images[0].data = append(images[0].data, make([]byte, left)...)
	}
	var total int64
	for _, in := range images {
		total += int64(len(in.data))
	}
	encoded, err := json.Marshal(imageRequestBody(c, images))
	if err != nil {
		t.Fatal(err)
	}
	if total != maxImageRequestBytes || len(encoded) >= maxImageRequestBody {
		t.Fatalf("%d image bytes make a %d byte body, want %d image bytes under %d", total, len(encoded), maxImageRequestBytes, maxImageRequestBody)
	}
	t.Logf("worst-case body %d bytes, %d under the limit", len(encoded), maxImageRequestBody-len(encoded))
}
