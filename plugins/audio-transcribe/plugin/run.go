package plugin

import (
	"fmt"
	"os"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func Main() {
	plugin, err := quivrplugin.New("")
	if err == nil {
		err = plugin.Normalizer(&normalizer{})
	}
	if err == nil {
		m := plugin.Manifest()
		// The SDK resolves QUIVR_PLUGIN_HOST and QUIVR_PLUGIN_PORT; log the
		// address it actually bound.
		err = plugin.ServeReady(func(addr string) {
			fmt.Fprintf(os.Stderr, "quivr-audio-transcribe: serving %s@%s (normalizer) on %s\n", m.ID, m.Version, addr)
		})
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "quivr-audio-transcribe:", err)
		os.Exit(1)
	}
}
