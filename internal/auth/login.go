package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/ui"
)

// DefaultTokenExpiration is the fallback expiration for browser auth tokens.
// Used only when JWT exp claim extraction fails (see extractJWTExpiry).
// PropelAuth access tokens typically expire in 15-30 minutes; 30 minutes is a
// safe conservative default that matches their typical token lifetime.
const DefaultTokenExpiration = 30 * time.Minute

// RecordLoginOrigin binds the just-saved login to the backend that issued it,
// so `revyl mcp serve` never sends it to another backend.
func (m *Manager) RecordLoginOrigin(devMode bool) {
	origin, err := config.BackendOrigin(config.GetBackendURL(devMode))
	if err == nil {
		err = m.SetCredentialOrigin(origin)
	}
	if err != nil {
		ui.PrintWarning("Could not record which backend issued this login: %v", err)
	}
}

// StoreInteractiveLogin validates a credential from an interactive flow and
// saves it as the active login.
//
// Parameters:
//   - devMode: Whether to use local development URLs.
//   - result: The credential the flow obtained.
//
// Returns:
//   - *api.ValidateAPIKeyResponse: The account the credential belongs to.
//   - error: A validation or persistence failure, already reported on stderr.
func (m *Manager) StoreInteractiveLogin(
	devMode bool,
	result *BrowserAuthResult,
) (*api.ValidateAPIKeyResponse, error) {
	client := api.NewClientWithDevMode(result.Token, devMode)
	validateCtx, validateCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer validateCancel()

	userInfo, err := client.ValidateAPIKey(validateCtx)
	if err != nil {
		var apiErr *api.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == 401 {
			ui.PrintError("Authentication token is invalid")
			return nil, fmt.Errorf("invalid authentication token")
		}
		ui.PrintError("Failed to validate credentials: %v", err)
		return nil, err
	}

	// Save credentials — persistent API key or short-lived access token
	isPersistentKey := result.AuthMethod == "api_key" && result.APIKeyID != ""

	if isPersistentKey {
		// Backend generated a long-lived API key — store it without expiry
		if err := m.SaveBrowserAPIKeyCredentials(result, result.APIKeyID); err != nil {
			ui.PrintError("Failed to save credentials: %v", err)
			return nil, err
		}
	} else {
		// Fallback: short-lived access token (original behaviour)
		if err := m.SaveBrowserCredentials(result, DefaultTokenExpiration); err != nil {
			ui.PrintError("Failed to save credentials: %v", err)
			return nil, err
		}
	}

	// Update with validated user info (may have more details than callback)
	// Use GetFileCredentials to bypass env var and get the just-saved credentials
	creds, err := m.GetFileCredentials()
	if err != nil {
		// Log warning but don't fail - credentials are saved, just not enriched
		ui.PrintWarning("Could not enrich credentials with user info: %v", err)
	} else if creds != nil {
		updated := false
		if userInfo.Email != "" && creds.Email != userInfo.Email {
			creds.Email = userInfo.Email
			updated = true
		}
		if userInfo.OrgID != "" && creds.OrgID != userInfo.OrgID {
			creds.OrgID = userInfo.OrgID
			updated = true
		}
		if userInfo.UserID != "" && creds.UserID != userInfo.UserID {
			creds.UserID = userInfo.UserID
			updated = true
		}
		if updated {
			if err := m.SaveCredentials(creds); err != nil {
				ui.PrintWarning("Could not save enriched credentials: %v", err)
			}
		}
	}

	m.RecordLoginOrigin(devMode)

	// When REVYL_API_KEY is set, mark the file credentials as the local
	// interactive override so subsequent commands resolve the browser account.
	if EnvironmentAPIKeyValue() != "" {
		if err := m.SetLocalAuthOverride(); err != nil {
			ui.PrintWarning("Could not persist local auth override: %v", err)
		}
	}

	return userInfo, nil
}

// LogOut clears the stored login, asks the backend to revoke the key an
// interactive login minted, and reports the result on stderr.
func (m *Manager) LogOut(devMode bool) error {
	creds, _ := m.GetFileCredentials()

	if err := m.ClearAuthenticationState(); err != nil {
		ui.PrintError("Failed to clear authentication state: %v", err)
		return err
	}

	if creds != nil && IsInteractiveLoginAuthMethod(creds.AuthMethod) && creds.APIKeyID != "" && creds.APIKey != "" {
		client := api.NewClientWithDevMode(creds.APIKey, devMode)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		err := client.RevokeCLIAPIKey(ctx, creds.APIKeyID)
		if err != nil {
			var apiErr *api.APIError
			switch {
			case errors.As(err, &apiErr) && (apiErr.StatusCode == 401 || apiErr.StatusCode == 404):
				// Already revoked or no longer valid. Continue clearing local credentials.
			default:
				ui.PrintWarning("Could not revoke browser auth key remotely: %v", err)
			}
		}
	}

	ui.PrintSuccess("Cleared stored credentials")
	if apiKey := EnvironmentAPIKeyValue(); apiKey != "" && !IsUnresolvedAPIKeyEnvironmentValue(apiKey) {
		ui.PrintWarning("REVYL_API_KEY env var is still set — it will continue to authenticate.")
		ui.PrintInfo("To fully log out: unset REVYL_API_KEY")
	}
	return nil
}
