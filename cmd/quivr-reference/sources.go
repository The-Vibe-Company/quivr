package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/app"
	"github.com/The-Vibe-Company/quivr/internal/buildinfo"
	"github.com/The-Vibe-Company/quivr/internal/online"
	plugincli "github.com/The-Vibe-Company/quivr/internal/plugins/cli"
	"github.com/The-Vibe-Company/quivr/internal/reference/commands"
	"github.com/The-Vibe-Company/quivr/internal/reference/mcp"
)

// cliSource reads the three command tables of the quivr binary. Online
// commands contribute their own --help output, so their flags, environment
// and exit codes are exactly what the binary prints.
func cliSource() (commands.Source, error) {
	engine := commands.Group{
		Title: "Engine commands",
		Needs: "a configuration file (`" + app.ConfigEnv + "`)",
		Intro: "Engine commands run Quivr itself and read the JSON configuration file named by `" + app.ConfigEnv + "`; `api`, `worker` and `migrate` connect to PostgreSQL, Temporal, object storage and Weaviate. `api` and `worker` run until interrupted; `migrate` exits when done. `migrate --contract` also applies deferred contract migrations and closes the application rollback window. `api` and `worker` take no flags. `storage status` and `journal` connect only to PostgreSQL. `storage compact-version-metadata` also connects to object storage and resumes the historical backfill after operators enable offload. `journal status` reads publication progress; mode changes require the documented writer-drain acknowledgement.",
		Env:   []commands.EnvVar{{Name: app.ConfigEnv, Meaning: "path of the JSON configuration file"}},
		ExitCodes: []commands.ExitCode{
			{Code: 0, Meaning: "stopped cleanly, or migrate finished"},
			{Code: 1, Meaning: "the process failed, or the command is unknown; the reason is logged as JSON on stderr"},
			{Code: 2, Meaning: "invalid command arguments"},
		},
	}
	for _, c := range app.Commands {
		usage := "quivr " + c.Name
		if c.Name == "migrate" {
			usage += " [--contract]"
		}
		if c.Name == "storage" {
			usage += " status\nquivr storage compact-version-metadata"
		}
		if c.Name == "journal" {
			usage += " status\nquivr journal activate --previous-writers-retired\nquivr journal legacy --writers-drained\nquivr journal restored --writers-drained"
		}
		engine.Commands = append(engine.Commands, commands.Command{Name: "quivr " + c.Name, Usage: usage, Summary: c.Summary})
	}

	offline := commands.Group{
		Title: "Offline commands",
		Needs: "nothing: works offline",
		Intro: "`quivr --version` prints the distribution release, revision, API version and plugin engine compatibility version. `quivr plugin` commands help write and certify a plugin. They need no configuration file and no running server. Run `quivr plugin` alone to list them.",
		ExitCodes: []commands.ExitCode{
			{Code: plugincli.ExitOK, Meaning: "success; for `test`, the plugin is certified"},
			{Code: plugincli.ExitInvalid, Meaning: "for plugin commands only: an invalid plugin or manifest, a target directory `init` cannot write, a plugin `dev` cannot start; for `test`, the plugin is not certified"},
			{Code: plugincli.ExitUsage, Meaning: "invalid flags or arguments"},
		},
	}
	offline.Commands = append(offline.Commands, commands.Command{Name: "quivr " + buildinfo.VersionFlag, Usage: "quivr " + buildinfo.VersionFlag, Summary: "Print build identity without configuration or a running server."})
	for _, c := range plugincli.Commands() {
		offline.Commands = append(offline.Commands, commands.Command{Name: "quivr plugin " + c.Name, Usage: c.Usage, Summary: c.Summary})
	}

	onlineGroup := commands.Group{
		Title: "Online commands",
		Needs: "a running server",
		Intro: "Online commands reach a running Quivr through its public HTTP API only, with an API key. They need no configuration file. Each prints its flags, environment and exit codes with `--help`, shown below.",
		Env: []commands.EnvVar{
			{Name: online.EnvAPIURL, Meaning: "base URL of the Quivr API; `--api-url` overrides it"},
			{Name: online.EnvAPIKey, Meaning: "API key sent as a bearer token; `--api-key` overrides it"},
		},
	}
	for _, c := range online.Commands {
		help, err := onlineHelp(c.Name)
		if err != nil {
			return commands.Source{}, err
		}
		onlineGroup.Commands = append(onlineGroup.Commands, commands.Command{Name: "quivr " + c.Name, Usage: c.Usage, Summary: c.Summary, Help: help})
	}

	return commands.Source{
		From:   "cmd/quivr-reference/sources.go",
		Intro:  "Every command of the `quivr` binary, from the tables the binary itself dispatches on, in `internal/app/run.go` (engine), `internal/plugins/cli/cli.go` (offline) and `internal/online/online.go` (online). The **Needs** column says whether a command runs the engine, works offline, or needs a running server. For the online commands in use, see [Search from the command line](https://docs.quivr.thevibecompany.co/guides/search#search-from-the-command-line); for AI agents, see [Connect an AI agent](https://docs.quivr.thevibecompany.co/guides/ai-agents) and the [MCP reference](mcp.md).",
		Groups: []commands.Group{engine, offline, onlineGroup},
	}, nil
}

// onlineHelp returns what `quivr <name> --help` prints.
func onlineHelp(name string) (string, error) {
	var stdout, stderr bytes.Buffer
	env := online.Env{Getenv: func(string) string { return "" }, Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr}
	if code := online.RunContext(context.Background(), name, []string{"--help"}, env); code != online.ExitOK {
		return "", fmt.Errorf("quivr %s --help exited %d: %s", name, code, stderr.String())
	}
	return stdout.String(), nil
}

func mcpSource() mcp.Source {
	return mcp.Source{
		From:     "internal/online/mcp_catalogue.go",
		Intro:    "`quivr mcp --profile <profile>` serves the tools of one profile to an AI agent over MCP (Model Context Protocol) on stdin and stdout. It needs a running server and an API key, like every online command. How to start it, cite a source and who can see what: [Connect an AI agent](https://docs.quivr.thevibecompany.co/guides/ai-agents). The command itself: [`quivr mcp`](cli.md#quivr-mcp).\n\n`quivr api` also serves the `read` profile over Streamable HTTP at `POST /mcp`, for an MCP client that connects to a URL. The endpoint is stateless and answers JSON: send `Content-Type: application/json` and `Accept: application/json, text/event-stream`; Any other method answers 405. A batch (a JSON array) and `subscriptions/listen` answer 400: each POST carries one message and gets one JSON response. Each request is authorized by its own `Authorization: Bearer` key, as `/v0` requests are: a missing or unknown key answers 401 `invalid_api_key`. A delegated key (visibility `enforce`) must also send exactly one valid `X-Quivr-Actor` and one `X-Quivr-Principals` header, or the request answers 403 `forbidden`; the tools then see only what those principals may. Tools never change data, and `ingest_text` and `read_receipt` are not offered. A refused tool call is a tool error with the public error code. `X-Correlation-Id` is kept on the API calls a tool makes. A request that outlives its 25 second deadline, counted from when it is received and including its body, answers 503 `content_unavailable` and its tool calls stop. A non-loopback `Host` on a loopback connection and a browser request whose `Origin` is not exactly the origin Quivr serves answer 403; for a reverse proxy on the same host and for the checks a gateway must make before it adds a key, see [Configuration](https://docs.quivr.thevibecompany.co/reference/configuration#the-mcp-endpoint-behind-a-gateway).",
		Profiles: online.MCPProfiles,
		Tools:    online.MCPTools,
	}
}
