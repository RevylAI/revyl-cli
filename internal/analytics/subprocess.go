package analytics

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/revyl/cli/internal/auth"
	"github.com/revyl/cli/internal/backendheaders"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/orgchoice"
)

const (
	telemetryHelperEnv      = "REVYL_TELEMETRY_HELPER"
	telemetryBackendURLEnv  = "REVYL_TELEMETRY_BACKEND_URL"
	maxTelemetryPayloadSize = 64 * 1024
	telemetrySendTimeout    = 2 * time.Second
)

func IsTelemetryHelper() bool {
	return os.Getenv(telemetryHelperEnv) == "1"
}

// Use a detached helper so analytics never holds up the user command.
func SpawnTelemetry(payload TelemetryPayload, backendURL string) {
	if len(payload.Events) == 0 {
		return
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil || len(payloadBytes) == 0 || len(payloadBytes) > maxTelemetryPayloadSize {
		return
	}

	exe, err := os.Executable()
	if err != nil || strings.TrimSpace(exe) == "" {
		return
	}

	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), telemetryHelperEnv+"=1")
	if backendURL = strings.TrimSpace(backendURL); backendURL != "" {
		cmd.Env = append(cmd.Env, telemetryBackendURLEnv+"="+backendURL)
	}
	cmd.Stdout = nil
	cmd.Stderr = nil

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return
	}
	releaseAPIKey, err := auth.PassEnvironmentAPIKey(cmd)
	if err != nil {
		return
	}
	err = cmd.Start()
	releaseAPIKey()
	if err != nil {
		return
	}

	_, _ = stdin.Write(payloadBytes)
	_ = stdin.Close()
	_ = cmd.Process.Release()
}

func RunTelemetryHelper(r io.Reader) {
	if r == nil {
		return
	}

	body, err := io.ReadAll(io.LimitReader(r, maxTelemetryPayloadSize+1))
	if err != nil || len(body) == 0 || len(body) > maxTelemetryPayloadSize {
		return
	}

	var payload TelemetryPayload
	if err := json.Unmarshal(body, &payload); err != nil || len(payload.Events) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), telemetrySendTimeout)
	defer cancel()

	manager := auth.NewManager()
	if manager.ChooseDefaultOrganization() != nil {
		return
	}
	token, err := manager.GetActiveToken()
	if err == nil && strings.TrimSpace(token) != "" {
		_ = postTelemetryPayload(ctx, body, token, helperBackendURL())
		return
	}

	signedOut, ok := signedOutTelemetryPayload(payload)
	if !ok {
		return
	}
	signedOutBody, err := json.Marshal(signedOut)
	if err != nil {
		return
	}
	_ = postTelemetryPayload(ctx, signedOutBody, "", helperBackendURL())
}

// signedOutTelemetryPayload keeps the facts an install without a credential
// reports, the first run and command lifecycle, without free text or a stale
// identity. The backend enforces the same rules.
func signedOutTelemetryPayload(payload TelemetryPayload) (TelemetryPayload, bool) {
	signedOut := TelemetryPayload{}
	for _, event := range payload.Events {
		switch event.Event {
		case CliFirstRunEvent, CliCommandStartedEvent, CliCommandCompletedEvent, CliCommandFailedEvent:
		default:
			continue
		}
		properties := make(map[string]interface{}, len(event.Properties))
		for key, value := range event.Properties {
			switch key {
			case "user_id", "org_id", "error_message", "output_tail", "intent":
				continue
			}
			properties[key] = value
		}
		event.Properties = properties
		signedOut.Events = append(signedOut.Events, event)
	}
	return signedOut, len(signedOut.Events) > 0
}

// postTelemetryPayload sends body with token, or to the signed-out ingest when
// token is empty.
func postTelemetryPayload(ctx context.Context, body []byte, token, backendURL string) error {
	backendURL = strings.TrimRight(strings.TrimSpace(backendURL), "/")
	if backendURL == "" {
		backendURL = config.ProdBackendURL
	}

	path := defaultBackendAnalyticsPath
	if token = strings.TrimSpace(token); token == "" {
		path = anonymousBackendAnalyticsPath
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, backendURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "revyl-cli")
	req.Header.Set("X-Revyl-Client", "cli")
	backendheaders.SetCloudAgentConversationContext(req)

	client := &http.Client{Transport: orgchoice.Transport(nil, backendURL)}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}

func helperBackendURL() string {
	if url := strings.TrimSpace(os.Getenv(telemetryBackendURLEnv)); url != "" {
		return url
	}
	return config.GetBackendURL(false)
}
