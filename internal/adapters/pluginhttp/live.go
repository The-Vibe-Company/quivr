package pluginhttp

import (
	"context"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/normalization"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/processing"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// LiveIngestor is the ingestion plugin of the Pipeline Plan: the plan the
// work a call's context carries is pinned to (plugins.Live.Pin), or else the
// active one at that moment. A derivation resolves it once for all its calls
// (processing.Routed). A process always follows a plan with an ingestion
// plugin: startup refuses one without.
type IngestionOwners interface {
	IngestionSpaceOwner(context.Context, string) (*plugins.Pin, error)
}

type LiveIngestor struct {
	Live *plugins.Live
	// Owners retains the registry owners of spaces still carried by older
	// generations after their plugin left the active plan.
	Owners     IngestionOwners
	BlobSource content.BlobSource
	Signer     normalization.Signer
	Media      content.IngestionMediaReader
}

var (
	_ processing.IngestionPlugin     = LiveIngestor{}
	_ processing.Routed              = LiveIngestor{}
	_ retrieval.QueryEncoder         = LiveIngestor{}
	_ retrieval.TargetedQueryEncoder = LiveIngestor{}
	_ retrieval.TargetedQueryEncoder = Ingestor{}
)

func (l LiveIngestor) now() Ingestor {
	return l.bound(l.Live.Set().Ingestion())
}

// Ingestor returns one pin bound to the work plan and source route.
func (l LiveIngestor) Ingestor(ctx context.Context, mediaType string) processing.IngestionPlugin {
	if pin := l.Live.Ingestor(ctx, mediaType); pin != nil {
		return l.bound(pin)
	}
	return nil
}

// ForSpace resolves the declared owner rather than the deployment default.
func (l LiveIngestor) ForSpace(ctx context.Context, space string) processing.IngestionPlugin {
	if pin := l.Live.SetFor(ctx).SpaceOwner(space); pin != nil {
		return l.bound(pin)
	}
	return nil
}

func (l LiveIngestor) Descriptor() processing.IngestionDescriptor { return l.now().Descriptor() }

// Owns is the query encoder's space lookup, including retained registry owners.
func (l LiveIngestor) Owns(space string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	pin, _ := l.queryOwner(ctx, space)
	return pin != nil
}
func (l LiveIngestor) SegmentAndEmbed(ctx context.Context, org, corpusID string, v content.Version, spaces []string) ([]processing.PluginSegment, error) {
	if owner := l.Ingestor(ctx, v.SourceMediaType); owner != nil {
		return owner.SegmentAndEmbed(ctx, org, corpusID, v, spaces)
	}
	return nil, ErrUnavailable
}
func (l LiveIngestor) queryOwner(ctx context.Context, space string) (*plugins.Pin, error) {
	if pin := l.Live.SetFor(ctx).SpaceOwner(space); pin != nil {
		return pin, nil
	}
	if l.Owners != nil {
		return l.Owners.IngestionSpaceOwner(ctx, space)
	}
	return nil, nil
}
func (l LiveIngestor) EncodeQuery(ctx context.Context, org, space, query string) ([]float32, error) {
	pin, err := l.queryOwner(ctx, space)
	if err != nil {
		return nil, err
	}
	if pin == nil {
		return nil, ErrUnavailable
	}
	return l.bound(pin).EncodeQuery(ctx, org, space, query)
}

// EncodeTargetedQuery encodes a text query for target segment modalities
// with the owner of space, including a retained registry owner.
func (l LiveIngestor) EncodeTargetedQuery(ctx context.Context, org, space, query string, targets []string) ([]float32, error) {
	pin, err := l.queryOwner(ctx, space)
	if err != nil {
		return nil, err
	}
	if pin == nil {
		return nil, ErrUnavailable
	}
	return l.bound(pin).EncodeTargetedQuery(ctx, org, space, query, targets)
}

// EncodeImageQuery encodes an image query with the owner of space, including
// a retained registry owner; it signs the query Blob with l's storage.
func (l LiveIngestor) EncodeImageQuery(ctx context.Context, org, space, blobID string) ([]float32, error) {
	pin, err := l.queryOwner(ctx, space)
	if err != nil {
		return nil, err
	}
	if pin == nil {
		return nil, ErrUnavailable
	}
	return l.bound(pin).EncodeImageQuery(ctx, org, space, blobID)
}

// bound is pin with the live plan and the Blob storage that query encoding
// and ingestion sign Blob references with.
func (l LiveIngestor) bound(pin *plugins.Pin) Ingestor {
	return Ingestor{Pin: pin, Live: l.Live, BlobSource: l.BlobSource, Signer: l.Signer, Media: l.Media}
}

func (l LiveIngestor) ResolveQueryEncoder(ctx context.Context, space string) (retrieval.QueryEncoder, string, error) {
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	pin, err := l.queryOwner(ctx, space)
	if err != nil {
		return nil, "", err
	}
	if pin == nil {
		return nil, "", nil
	}
	return l.bound(pin).ResolveQueryEncoder(ctx, space)
}
