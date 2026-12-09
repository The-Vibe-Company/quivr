package plugin

import (
	"bytes"
	"encoding/json"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const (
	transcriptionPath         = "/v1/audio/transcriptions"
	defaultTranscriptionModel = "CohereLabs/cohere-transcribe-2.0-vllm"
)

type config struct {
	EndpointURL      string `json:"endpoint_url"`
	APIKeyEnv        string `json:"api_key_env"`
	Model            string `json:"model"`
	Language         string `json:"language"`
	Mode             string `json:"transcript_mode"`
	Diarize          bool   `json:"diarize"`
	MaxInputBytes    int64  `json:"max_input_bytes"`
	MaxDuration      int    `json:"max_duration_s"`
	RequestTimeoutMS int    `json:"request_timeout_ms"`
}

var (
	envName      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	languageCode = regexp.MustCompile(`^(auto|[a-z]{2})$`)
)

func decodeConfig(raw json.RawMessage) (config, error) {
	cfg := config{
		Model: defaultTranscriptionModel, Language: "auto", Mode: "clean",
		MaxInputBytes: 100 << 20, MaxDuration: 1800, RequestTimeoutMS: 90000,
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil || !json.Valid(raw) {
		return cfg, invalidConfig("configuration must be an object with supported keys")
	}
	endpoint, err := url.Parse(cfg.EndpointURL)
	if err != nil || len(cfg.EndpointURL) > 2048 || endpoint.Hostname() == "" || endpoint.User != nil ||
		endpoint.ForceQuery || endpoint.RawQuery != "" || endpoint.Fragment != "" ||
		(endpoint.Scheme != "https" && (endpoint.Scheme != "http" || !loopback(endpoint.Hostname()))) {
		return cfg, invalidConfig("endpoint_url must be HTTPS or loopback HTTP, without credentials, query, or fragment")
	}
	base := strings.TrimRight(endpoint.Path, "/")
	switch {
	case strings.HasSuffix(base, transcriptionPath):
		endpoint.Path = base
	case strings.HasSuffix(base, "/v1"):
		endpoint.Path = base + "/audio/transcriptions"
	default:
		endpoint.Path = base + transcriptionPath
	}
	cfg.EndpointURL = endpoint.String()
	switch {
	case cfg.APIKeyEnv != "" && !envName.MatchString(cfg.APIKeyEnv):
		return cfg, invalidConfig("invalid api_key_env name")
	case strings.TrimSpace(cfg.Model) == "" || len([]rune(cfg.Model)) > 128:
		return cfg, invalidConfig("model must contain 1 to 128 characters")
	case !languageCode.MatchString(cfg.Language):
		return cfg, invalidConfig("language must be auto or a two-letter language code")
	case cfg.Mode != "clean" && cfg.Mode != "verbatim":
		return cfg, invalidConfig("transcript_mode must be clean or verbatim")
	case cfg.MaxInputBytes < 1 || cfg.MaxInputBytes > 100<<20:
		return cfg, invalidConfig("max_input_bytes must be between 1 and 104857600")
	case cfg.MaxDuration < 1 || cfg.MaxDuration > 1800:
		return cfg, invalidConfig("max_duration_s must be between 1 and 1800")
	case cfg.RequestTimeoutMS < 1 || cfg.RequestTimeoutMS > 105000:
		return cfg, invalidConfig("request_timeout_ms must be between 1 and 105000")
	}
	return cfg, nil
}

func (c config) requestTimeout() time.Duration {
	return time.Duration(c.RequestTimeoutMS) * time.Millisecond
}

func invalidConfig(message string) error {
	return quivrplugin.TerminalError("invalid_configuration", message)
}

func loopback(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}
