package s3_test

import (
	"fmt"
	"sync"
	"testing"
)

// TestConcurrentPutsShareRequestInputs runs many writes through one store at
// once. The shared bucket and create-only pointers are read-only request
// inputs; -race fails if a request mutates them across tenants.
func TestConcurrentPutsShareRequestInputs(t *testing.T) {
	fake := newFakeS3(t)
	blobs := fake.store()
	data := []byte("shared request inputs")
	const tenants = 16
	var wg sync.WaitGroup
	errs := make(chan error, tenants)
	for i := range tenants {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := blobs.Put(t.Context(), fmt.Sprintf("tenant-%d", i), data); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
