package multicall

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestDispatchByArgv0SubcommandListAndUnknown(t *testing.T) {
	var called string
	var gotArgs []string
	record := func(name string) Entry {
		return func(args []string) {
			called = name
			gotArgs = append([]string(nil), args...)
		}
	}
	registry := map[string]Entry{
		"rss":              record("rss"),
		"multimodal-embed": record("multimodal-embed"),
	}

	cases := []struct {
		name     string
		argv     []string
		wantName string
		wantArgs []string
	}{
		{name: "symlink with quivr prefix", argv: []string{"/usr/local/bin/quivr-rss"}, wantName: "rss"},
		{name: "symlink with args", argv: []string{"/usr/local/bin/quivr-multimodal-embed", "configure", "/tmp/c.json"}, wantName: "multimodal-embed", wantArgs: []string{"configure", "/tmp/c.json"}},
		{name: "explicit subcommand", argv: []string{"/usr/local/bin/quivr-plugins", "multimodal-embed", "configure", "/tmp/c.json"}, wantName: "multimodal-embed", wantArgs: []string{"configure", "/tmp/c.json"}},
		{name: "explicit subcommand with quivr prefix", argv: []string{"quivr-plugins", "quivr-rss"}, wantName: "rss"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called, gotArgs = "", nil
			var out, errBuf bytes.Buffer
			if code := Execute(tc.argv, registry, &out, &errBuf); code != 0 {
				t.Fatalf("Execute(%v) = %d, stderr=%q", tc.argv, code, errBuf.String())
			}
			if called != tc.wantName || !reflect.DeepEqual(gotArgs, tc.wantArgs) {
				t.Fatalf("dispatched (%q, %v), want (%q, %v)", called, gotArgs, tc.wantName, tc.wantArgs)
			}
		})
	}

	var out, errBuf bytes.Buffer
	if code := Execute([]string{"quivr-plugins", "--list"}, registry, &out, &errBuf); code != 0 {
		t.Fatalf("--list exited %d: %s", code, errBuf.String())
	}
	if got := strings.TrimSpace(out.String()); got != "multimodal-embed\nrss" {
		t.Fatalf("--list = %q, want sorted plugin names", got)
	}

	out.Reset()
	errBuf.Reset()
	if code := Execute([]string{"quivr-plugins", "unknown"}, registry, &out, &errBuf); code != 2 {
		t.Fatalf("unknown plugin exited %d, want 2", code)
	}
	if !strings.Contains(errBuf.String(), "available plugins: multimodal-embed, rss") {
		t.Fatalf("stderr = %q, want available plugin list", errBuf.String())
	}
}

func TestRoleBinariesListExpectedPluginsAndConfigureMultimodalEmbed(t *testing.T) {
	dir := t.TempDir()
	targets := []struct {
		pkg  string
		want []string
	}{
		{pkg: "./cmd/quivr-plugins", want: []string{"core-ingest", "core-retrieve", "image-metadata", "m365-mail", "multimodal-embed", "newsroom-retrieve", "object-storage-archive", "object-storage-prefix", "rss", "x-list"}},
		{pkg: "./cmd/quivr-plugins-api", want: []string{"core-ingest", "core-retrieve", "multimodal-embed", "newsroom-retrieve", "x-list"}},
		{pkg: "./cmd/quivr-plugins-worker", want: []string{"audio-transcribe", "core-ingest", "image-metadata", "m365-mail", "multimodal-embed", "object-storage-archive", "object-storage-prefix", "rss", "x-list"}},
	}

	goBin := filepath.Join(runtime.GOROOT(), "bin", "go")
	example := filepath.Join("..", "..", "plugins", "multimodal-embed", "examples", "embeddinggemma-2.json")
	for _, target := range targets {
		name := filepath.Base(target.pkg)
		bin := filepath.Join(dir, name)
		build := exec.Command(goBin, "build", "-trimpath", "-ldflags", "-s -w", "-o", bin, target.pkg)
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("go build %s: %v\n%s", target.pkg, err, out)
		}

		listed, err := exec.Command(bin, "--list").Output()
		if err != nil {
			t.Fatalf("%s --list: %v", name, err)
		}
		got := strings.Fields(string(listed))
		if !reflect.DeepEqual(got, target.want) {
			t.Fatalf("%s --list = %v, want %v", name, got, target.want)
		}

		// Verify multimodal-embed configure works through both symlink dispatch and subcommand dispatch.
		link := filepath.Join(t.TempDir(), "quivr-multimodal-embed")
		if err := os.Symlink(bin, link); err != nil {
			t.Fatal(err)
		}
		for _, cmd := range [][]string{{bin, "multimodal-embed", "configure", example}, {link, "configure", example}} {
			raw, err := exec.Command(cmd[0], cmd[1:]...).Output()
			if err != nil {
				t.Fatalf("%v failed: %v", cmd, err)
			}
			var manifest struct {
				ID  string `json:"id"`
				Run struct {
					Command []string `json:"command"`
				} `json:"run"`
			}
			if err := json.Unmarshal(raw, &manifest); err != nil {
				t.Fatalf("%v produced invalid JSON: %v", cmd, err)
			}
			if manifest.ID != "multimodal.embed" {
				t.Fatalf("%v manifest id = %q, want multimodal.embed", cmd, manifest.ID)
			}
			if !reflect.DeepEqual(manifest.Run.Command, []string{bin, "multimodal-embed"}) {
				t.Fatalf("%v run.command = %v, want %v", cmd, manifest.Run.Command, []string{bin, "multimodal-embed"})
			}
		}
	}
}
