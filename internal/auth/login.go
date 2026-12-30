package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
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

	account := *result
	if userInfo.Email != "" {
		account.Email = userInfo.Email
	}
	if userInfo.OrgID != "" {
		account.OrgID = userInfo.OrgID
	}
	if userInfo.UserID != "" {
		account.UserID = userInfo.UserID
	}
	account.OrgName = userInfo.OrgName
	account.OrganizationPinned = userInfo.OrganizationPinned != nil && *userInfo.OrganizationPinned

	// Save credentials — persistent API key or short-lived access token
	isPersistentKey := result.AuthMethod == "api_key" && result.APIKeyID != ""

	if isPersistentKey {
		// Backend generated a long-lived API key — store it without expiry
		if err := m.SaveBrowserAPIKeyCredentials(&account, result.APIKeyID); err != nil {
			ui.PrintError("Failed to save credentials: %v", err)
			return nil, err
		}
	} else {
		// Fallback: short-lived access token (original behaviour)
		if err := m.SaveBrowserCredentials(&account, DefaultTokenExpiration); err != nil {
			ui.PrintError("Failed to save credentials: %v", err)
			return nil, err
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

// LogOut removes every stored login, asks the backend that issued each to
// revoke the key an interactive login minted, and reports the result on stderr.
func (m *Manager) LogOut() error {
	file, _ := m.readCredentialsFile()

	if err := m.ClearAuthenticationState(); err != nil {
		ui.PrintError("Failed to clear authentication state: %v", err)
		return err
	}

	var logins []Credentials
	if file != nil {
		logins = append([]Credentials{file.Credentials}, file.OtherLogins...)
	}
	for _, login := range logins {
		revokeLogin(login)
	}

	if len(logins) > 1 {
		descriptions := make([]string, len(logins))
		for index, login := range logins {
			descriptions[index] = describeLogin(login)
		}
		ui.PrintSuccess("Cleared %d stored logins: %s", len(logins), strings.Join(descriptions, ", "))
	} else {
		ui.PrintSuccess("Cleared stored credentials")
	}
	warnEnvironmentKeyRemains()
	return nil
}
