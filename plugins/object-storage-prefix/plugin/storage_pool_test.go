package plugin

import (
	"encoding/json"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestClientPoolReusesClientsAndSeparatesCredentials(t *testing.T) {
	pool := newClientPool()
	defer pool.close()
	decode := func(endpoint string) prefixConfig {
		t.Helper()
		c, err := decodeConfig(makeConfig(t, map[string]any{
			"bucket": "demo", "prefix": "feed/", "region": "us-east-1", "endpoint": endpoint,
		}))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	cfg := decode("http://127.0.0.1:9000")
	cred := makeCred(t)
	first, err := pool.storage(cfg, cred)
	if err != nil {
		t.Fatal(err)
	}
	second, err := pool.storage(cfg, cred)
	if err != nil {
		t.Fatal(err)
	}
	if first.client != second.client || first.transport != second.transport {
		t.Fatal("same configuration and credential did not reuse the S3 client")
	}

	var other quivrplugin.Credential
	if err := json.Unmarshal([]byte(`{"access_key_id":"other-key","secret_access_key":"other-secret"}`), &other); err != nil {
		t.Fatal(err)
	}
	changed, err := pool.storage(cfg, other)
	if err != nil {
		t.Fatal(err)
	}
	if changed.client == first.client {
		t.Fatal("a different credential reused the S3 client")
	}

	otherEndpoint, err := pool.storage(decode("http://127.0.0.1:9001"), cred)
	if err != nil {
		t.Fatal(err)
	}
	if otherEndpoint.client == first.client {
		t.Fatal("a different endpoint reused the S3 client")
	}
}
