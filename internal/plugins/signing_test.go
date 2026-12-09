package plugins_test

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

func TestSigningKeysRejectAmbiguousConfiguration(t *testing.T) {
	secret := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	valid := `{"active":"current","keys":[{"id":"current","secret":"` + secret + `"}]}`
	if _, err := plugins.ParseSigningKeys([]byte(valid)); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{
		"duplicate selection": strings.Replace(valid, `"active":"current"`, `"active":"current","active":"current"`, 1),
		"duplicate secret":    strings.Replace(valid, `"secret":"`+secret+`"`, `"secret":"`+secret+`","secret":"`+secret+`"`, 1),
		"null start":          strings.Replace(valid, `"id":"current"`, `"id":"current","not_before":null`, 1),
		"null expiry":         strings.Replace(valid, `"id":"current"`, `"id":"current","not_after":null`, 1),
		"unknown member":      strings.Replace(valid, `"id":"current"`, `"id":"current","extra":0`, 1),
		"noncanonical secret": strings.Replace(valid, secret, secret+`\n`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := plugins.ParseSigningKeys([]byte(raw)); err != plugins.ErrSigningKeys {
				t.Fatalf("error = %v, want generic configuration rejection", err)
			}
		})
	}
}

func TestEngineSigningKeysFileRotation(t *testing.T) {
	const pluginID = "test.signing"
	t.Setenv(plugins.EnvSigningKeys, "")
	dir := t.TempDir()
	path := filepath.Join(dir, "keys.json")
	t.Setenv(plugins.EnvSigningKeys+"_FILE", path)
	stamp := time.Unix(1_700_000_000, 0)
	secret := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	writeRing := func(path, id, suffix string, modified time.Time) {
		t.Helper()
		raw := fmt.Sprintf(`{%q:{"active":%q,"keys":[{"id":%q,"secret":%q}]}}`, pluginID, id, id, secret)
		if err := os.WriteFile(path, []byte(raw+suffix), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
	}
	checkActive := func(want string) {
		t.Helper()
		ring, err := plugins.EngineSigningKeys(pluginID)
		if err != nil || ring.Active != want {
			t.Fatalf("active key = %q, error = %v, want %q", ring.Active, err, want)
		}
	}

	writeRing(path, "first", "", stamp)
	checkActive("first")

	// In-place rotation at the same size.
	stamp = stamp.Add(time.Second)
	writeRing(path, "mtime", "", stamp)
	checkActive("mtime")

	// Atomic rotation at the same size and mtime.
	next := filepath.Join(dir, "next.json")
	writeRing(next, "inode", "", stamp)
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
	checkActive("inode")

	// In-place rotation at the same mtime with a different size.
	writeRing(path, "bytes", "\r\n", stamp)
	checkActive("bytes")

	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := plugins.EngineSigningKeys(pluginID); err != plugins.ErrSigningKeys {
		t.Fatalf("invalid replacement returned %v, want ErrSigningKeys", err)
	}
}

func TestEngineSigningKeysReturnedRingCanBeEdited(t *testing.T) {
	const pluginID = "test.signing"
	secret := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	t.Setenv(plugins.EnvSigningKeys+"_FILE", "")
	t.Setenv(plugins.EnvSigningKeys, `{"test.signing":{"active":"key","keys":[{"id":"key","secret":"`+secret+`"}]}}`)

	ring, err := plugins.EngineSigningKeys(pluginID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	sign := func(ring plugins.SigningKeys) error {
		_, err := plugins.EngineToken(ring, pluginID, "GET", "/v0/discovery", nil, now, now.Add(time.Minute))
		return err
	}
	ring.Keys[0].NotAfter = now.Unix()
	if err := sign(ring); err != plugins.ErrSigningKeys {
		t.Fatalf("edited ring signed at expiry, error = %v", err)
	}

	fresh, err := plugins.EngineSigningKeys(pluginID)
	if err != nil {
		t.Fatal(err)
	}
	if err := sign(fresh); err != nil {
		t.Fatalf("editing a returned ring affected a fresh lookup: %v", err)
	}
}
