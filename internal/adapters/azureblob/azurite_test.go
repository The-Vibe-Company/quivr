package azureblob

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/The-Vibe-Company/quivr/internal/outbound"
)

// Azurite's basic OAuth mode checks the issuer, audience and timestamps of
// this synthetic JWT. The emulator issues and verifies the delegation SAS.
type emulatorCredential struct{}

func (emulatorCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	now := time.Now()
	expires := now.Add(time.Hour)
	claims, err := json.Marshal(map[string]any{
		"aud": "https://storage.azure.com", "iss": "https://sts.windows.net/00000000-0000-0000-0000-000000000002/",
		"iat": now.Unix(), "nbf": now.Add(-time.Minute).Unix(), "exp": expires.Unix(),
		"oid": "00000000-0000-0000-0000-000000000001", "tid": "00000000-0000-0000-0000-000000000002",
	})
	if err != nil {
		return azcore.AccessToken{}, err
	}
	encode := base64.RawURLEncoding.EncodeToString
	return azcore.AccessToken{
		Token:     encode([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + encode(claims) + ".",
		ExpiresOn: expires,
	}, nil
}

func startAzurite(t testing.TB) (*Store, *http.Client) {
	t.Helper()
	const host = "devstoreaccount1.localhost"
	const startupTimeout = 15 * time.Second
	dir := t.TempDir()
	cert := filepath.Join(dir, "cert.pem")
	key := filepath.Join(dir, "key.pem")
	command := exec.Command("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
		"-keyout", key, "-out", cert, "-subj", "/CN="+host, "-addext", "subjectAltName=DNS:"+host)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("generate Azurite TLS certificate: %v: %s", err, output)
	}
	command = exec.Command("azurite-blob", "--blobHost", "127.0.0.1", "--blobPort", "0", "--location", dir,
		"--oauth", "basic", "--cert", cert, "--key", key, "--silent", "--disableTelemetry")
	lines, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = command.Stdout
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	})
	ready := make(chan string, 1)
	var outputMu sync.Mutex
	var startupOutput strings.Builder
	startupLog := func() string {
		outputMu.Lock()
		defer outputMu.Unlock()
		return startupOutput.String()
	}
	go func() {
		defer close(ready)
		reader := bufio.NewReader(lines)
		for {
			line, err := reader.ReadString('\n')
			outputMu.Lock()
			startupOutput.WriteString(line)
			outputMu.Unlock()
			if err != nil {
				return
			}
			if address, ok := strings.CutPrefix(line, "Azurite Blob service successfully listens on "); ok {
				ready <- strings.TrimSpace(address)
				_, _ = io.Copy(io.Discard, reader)
				return
			}
		}
	}()
	var address string
	select {
	case address = <-ready:
		if address == "" {
			t.Fatalf("Azurite exited before listening; startup output:\n%s", startupLog())
		}
	case <-time.After(startupTimeout):
		t.Fatalf("Azurite did not start within %s; startup output:\n%s", startupTimeout, startupLog())
	}
	address = strings.TrimPrefix(address, "https://")
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatalf("invalid Azurite listening address %q", address)
	}
	pem, err := os.ReadFile(cert)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		t.Fatal("Azurite certificate is invalid")
	}
	transport := outbound.Transport(&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12})
	transport.Proxy = nil
	transport.DisableCompression = true
	dialer := &net.Dialer{}
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, address)
	}
	t.Cleanup(transport.CloseIdleConnections)
	store, err := newStore(Config{Endpoint: "https://" + host + ":" + port, Container: "objects"}, emulatorCredential{}, transport)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := store.container.Create(ctx, nil); err != nil {
		t.Fatal(err)
	}
	return store, &http.Client{Transport: transport, Timeout: 5 * time.Second, CheckRedirect: outbound.CheckRedirect}
}
