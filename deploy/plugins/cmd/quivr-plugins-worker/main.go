// Command quivr-plugins-worker bundles only the first-party Go plugins run by
// worker services (connectors and ingestion, excluding API-only retrieval).
package main

import (
	multicall "github.com/The-Vibe-Company/quivr/deploy/plugins"
	audiotranscribe "github.com/The-Vibe-Company/quivr/plugins/audio-transcribe/plugin"
	coreingest "github.com/The-Vibe-Company/quivr/plugins/core-ingest/plugin"
	imagemetadata "github.com/The-Vibe-Company/quivr/plugins/image-metadata/plugin"
	m365mail "github.com/The-Vibe-Company/quivr/plugins/m365-mail/plugin"
	archive "github.com/The-Vibe-Company/quivr/plugins/object-storage-archive/plugin"
	prefix "github.com/The-Vibe-Company/quivr/plugins/object-storage-prefix/plugin"
	rss "github.com/The-Vibe-Company/quivr/plugins/rss/plugin"
	xlist "github.com/The-Vibe-Company/quivr/plugins/x-list/plugin"
)

func main() {
	multicall.Run(map[string]multicall.Entry{
		"audio-transcribe":       multicall.MainFunc(audiotranscribe.Main),
		"core-ingest":            multicall.MainFunc(coreingest.Main),
		"image-metadata":         multicall.MainFunc(imagemetadata.Main),
		"m365-mail":              multicall.MainFunc(m365mail.Main),
		"object-storage-archive": multicall.MainFunc(archive.Main),
		"object-storage-prefix":  multicall.MainFunc(prefix.Main),
		"rss":                    multicall.MainFunc(rss.Main),
		"multimodal-embed":       multicall.MultimodalEmbed,
		"x-list":                 multicall.MainFunc(xlist.Main),
	})
}
