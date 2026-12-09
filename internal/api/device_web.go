package api

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/google/uuid"
)

type DeviceWebViewport struct {
	Width             *int     `json:"width,omitempty"`
	Height            *int     `json:"height,omitempty"`
	DeviceScaleFactor *float64 `json:"device_scale_factor,omitempty"`
}

// DeviceWebSignIn names the org secret launch variable that signs the
// session's sign-in code. It never carries the secret value.
type DeviceWebSignIn struct {
	Path       string `json:"path"`
	SecretName string `json:"secret_name"`
}

type DeviceWebOptions struct {
	SecretEnvVars map[string]string                         `json:"secret_env_vars,omitempty"`
	Viewport      *DeviceWebViewport                        `json:"viewport,omitempty"`
	SignIn        *DeviceWebSignIn                          `json:"sign_in,omitempty"`
	Browser       CognisimSchemasSchemasWebSchemaWebBrowser `json:"browser,omitempty"`
	Accessibility *WebAccessibilitySettings                 `json:"accessibility,omitempty"`
}

const WebZoomMaxPercent = 400

func ParseWebZoomPercent(zoom int) (int, error) {
	if zoom < 100 || zoom > WebZoomMaxPercent {
		return 0, fmt.Errorf("--zoom must be a browser zoom from 100 to %d percent; got %d", WebZoomMaxPercent, zoom)
	}
	return zoom, nil
}

// WebAccessibilityChange is a web worker's set_accessibility_settings body;
// the settings it omits stay, and a viewport without a height keeps the
// current height.
type WebAccessibilityChange struct {
	Appearance   *string            `json:"appearance,omitempty"`
	ReduceMotion *bool              `json:"reduce_motion,omitempty"`
	ZoomPercent  *int               `json:"zoom_percent,omitempty"`
	Viewport     *DeviceWebViewport `json:"viewport,omitempty"`
}

// WebAccessibilityState is the accessibility settings a web worker applied
// and its viewport before zoom.
type WebAccessibilityState struct {
	Appearance   *string           `json:"appearance"`
	ReduceMotion bool              `json:"reduce_motion"`
	ZoomPercent  int               `json:"zoom_percent"`
	Viewport     DeviceWebViewport `json:"viewport"`
}

type ExternalURLBuildRequest struct {
	BranchID   string                 `json:"branch_id,omitempty"`
	BranchName string                 `json:"branch_name,omitempty"`
	URL        string                 `json:"url"`
	CommitSHA  string                 `json:"commit_sha,omitempty"`
	Metadata   map[string]interface{} `json:"metadata,omitempty"`
}

type WebBuild struct {
	AutoGitBranchEnabled *bool        `json:"auto_git_branch_enabled,omitempty"`
	ID                   string       `json:"id"`
	AppID                string       `json:"app_id"`
	ArtifactKind         string       `json:"artifact_kind"`
	Version              string       `json:"version,omitempty"`
	WasReused            bool         `json:"was_reused,omitempty"`
	BranchID             string       `json:"branch_id,omitempty"`
	BranchName           string       `json:"branch_name,omitempty"`
	BranchSource         BranchSource `json:"branch_source,omitempty"`
	GitBranchName        string       `json:"git_branch_name,omitempty"`
	DeployURL            string       `json:"deploy_url,omitempty"`
	// Metadata.Web describes how Revyl runs a bundle build; nil on URL builds.
	Metadata struct {
		Web *WebBuildMetadata `json:"web,omitempty"`
	} `json:"metadata,omitempty"`
}

type ExternalURLBuild = WebBuild

func (c *Client) CreateExternalURLBuild(ctx context.Context, appID string, request *ExternalURLBuildRequest) (*ExternalURLBuild, error) {
	resp, err := c.doRequestOnce(ctx, "POST", fmt.Sprintf("/api/v1/apps/%s/builds/external", url.PathEscape(appID)), request)
	if err != nil {
		return nil, err
	}
	var result ExternalURLBuild
	if err := parseResponse(resp, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *Client) GetExternalURLBuild(ctx context.Context, buildID string) (*ExternalURLBuild, error) {
	return c.GetWebBuild(ctx, buildID)
}

func (c *Client) GetWebBuild(ctx context.Context, buildID string) (*WebBuild, error) {
	resp, err := c.doRequest(ctx, "GET", fmt.Sprintf("/api/v1/apps/builds/%s", url.PathEscape(buildID)), nil)
	if err != nil {
		return nil, err
	}
	var result WebBuild
	if err := parseResponse(resp, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// GetLatestWebBuild resolves the newest URL or bundle build using branch policy.
func (c *Client) GetLatestWebBuild(ctx context.Context, appID string, selection BuildSelection) (*WebBuild, error) {
	if selection.Mode == "" {
		selection.Mode = BuildSelectionModeLatest
	}
	if selection.Mode != BuildSelectionModeLatest && selection.Mode != BuildSelectionModeLatestAllBranches || selection.BuildID != "" {
		return nil, fmt.Errorf("latest Web build requires latest or latest_all_branches selection")
	}
	if err := selection.Validate(); err != nil {
		return nil, err
	}
	resp, err := c.doRequest(ctx, "POST", "/api/v1/apps/resolve?include_download_url=false", buildResolutionRequest{
		AppID: appID, BranchID: selection.BranchID, BranchName: selection.BranchName,
		GitBranchName: gitBranchNameFor(selection.Mode, selection.GitBranchName), BuildSelection: selection.Mode,
	})
	if err != nil {
		return nil, err
	}
	var result BuildResolutionResponse
	if err := parseResponse(resp, &result); err != nil {
		return nil, err
	}
	if result.ResolutionStatus == nil {
		return nil, fmt.Errorf("latest Web build response omitted a resolution status")
	}
	switch *result.ResolutionStatus {
	case BuildResolutionResponseResolutionStatusBranchHasNoBuilds, BuildResolutionResponseResolutionStatusNoCompatibleBuild:
		return nil, nil
	case BuildResolutionResponseResolutionStatusResolved:
	default:
		return nil, fmt.Errorf("latest Web build response contained an unknown resolution status")
	}
	if result.BuildVarId.String() != appID || !strings.EqualFold(result.Platform, "web") || result.VersionId == nil || *result.VersionId == uuid.Nil || result.ArtifactKind == nil || !IsWebBuildArtifactKind(*result.ArtifactKind) {
		return nil, fmt.Errorf("latest Web build response did not contain a URL or bundle build on the selected app")
	}
	build := &WebBuild{ID: result.VersionId.String(), AppID: appID, ArtifactKind: *result.ArtifactKind}
	build.AutoGitBranchEnabled = result.AutoGitBranchEnabled
	if result.BranchId != nil {
		build.BranchID = result.BranchId.String()
	}
	if result.BranchName != nil {
		build.BranchName = *result.BranchName
	}
	if result.Version != nil {
		build.Version = *result.Version
	}
	if result.BranchSource != nil {
		build.BranchSource = *result.BranchSource
	}
	if result.GitBranchName != nil {
		build.GitBranchName = *result.GitBranchName
	}
	return build, nil
}

func IsWebBuildArtifactKind(kind string) bool {
	return kind == "web_external" || kind == "web_bundle"
}

func (c *Client) GetLatestExternalURLBuild(ctx context.Context, appID string) (*WebBuild, error) {
	build, err := c.GetLatestWebBuild(ctx, appID, BuildSelection{Mode: BuildSelectionModeLatest})
	if err != nil || build == nil {
		return nil, err
	}
	if build.ArtifactKind != "web_external" {
		return nil, fmt.Errorf("latest URL build response did not contain a URL build")
	}
	return build, nil
}
