package plugin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const maxPooledClients = 16

type s3Clients struct {
	transport *http.Transport
	client    *s3.Client
}

type pooledClients struct {
	clients  *s3Clients
	lastUsed time.Time
}

// clientPool reuses S3 clients and their idle HTTP connections across
// invocations. Clients are keyed by everything that affects signing or
// routing, so a credential change never shares a connection.
type clientPool struct {
	mu      sync.Mutex
	entries map[string]*pooledClients
}

func newClientPool() *clientPool {
	return &clientPool{entries: map[string]*pooledClients{}}
}

func clientPoolKey(c prefixConfig, secret storageSecret) string {
	b, _ := json.Marshal([]string{c.Region, c.Endpoint, secret.AccessKeyID, secret.SecretAccessKey, secret.SessionToken})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (p *clientPool) storage(c prefixConfig, credential quivrplugin.Credential) (*storage, error) {
	secret, err := decodeStorageSecret(credential)
	if err != nil {
		return nil, err
	}
	key := clientPoolKey(c, secret)
	p.mu.Lock()
	if entry := p.entries[key]; entry != nil {
		entry.lastUsed = time.Now()
		clients := entry.clients
		p.mu.Unlock()
		return &storage{client: clients.client, cfg: c, transport: clients.transport}, nil
	}
	var stale *s3Clients
	if len(p.entries) >= maxPooledClients {
		var oldestKey string
		var oldest time.Time
		for k, entry := range p.entries {
			if oldestKey == "" || entry.lastUsed.Before(oldest) {
				oldestKey, oldest = k, entry.lastUsed
			}
		}
		if entry := p.entries[oldestKey]; entry != nil {
			stale = entry.clients
			delete(p.entries, oldestKey)
		}
	}
	p.mu.Unlock()
	if stale != nil {
		stale.transport.CloseIdleConnections()
	}

	tr, client := newStorageClients(c, secret)
	clients := &s3Clients{transport: tr, client: client}
	p.mu.Lock()
	if entry := p.entries[key]; entry != nil {
		p.mu.Unlock()
		tr.CloseIdleConnections()
		return &storage{client: entry.clients.client, cfg: c, transport: entry.clients.transport}, nil
	}
	p.entries[key] = &pooledClients{clients: clients, lastUsed: time.Now()}
	p.mu.Unlock()
	return &storage{client: client, cfg: c, transport: tr}, nil
}

func (p *clientPool) close() {
	p.mu.Lock()
	entries := make([]*s3Clients, 0, len(p.entries))
	for k, entry := range p.entries {
		entries = append(entries, entry.clients)
		delete(p.entries, k)
	}
	p.mu.Unlock()
	for _, clients := range entries {
		clients.transport.CloseIdleConnections()
	}
}
