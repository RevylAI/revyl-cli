package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const pendingDeviceAuthorizationFilename = "pending-device-authorization.json"

// PendingDeviceAuthorization is a device approval this install started without
// waiting for it, kept so a later invocation can redeem it once a person
// approves. The device code is the secret that redeems the credential, so the
// file is owner-only and never printed.
type PendingDeviceAuthorization struct {
	DeviceCode    string `json:"device_code"`
	UserCode      string `json:"user_code"`
	ApprovalURL   string `json:"approval_url"`
	BackendOrigin string `json:"backend_origin"`
	// Organization is what 'revyl auth login --org' named, when it was given.
	Organization string    `json:"organization,omitempty"`
	Interval     int       `json:"interval"`
	CreatedAt    time.Time `json:"created_at"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// RemainingAt returns how long the authorization stays redeemable after now.
func (p *PendingDeviceAuthorization) RemainingAt(now time.Time) time.Duration {
	return p.ExpiresAt.Sub(now)
}

func (m *Manager) pendingDeviceAuthorizationPath() string {
	return filepath.Join(m.configDir, pendingDeviceAuthorizationFilename)
}

// SavePendingDeviceAuthorization replaces the stored pending authorization.
func (m *Manager) SavePendingDeviceAuthorization(pending *PendingDeviceAuthorization) error {
	data, err := json.MarshalIndent(pending, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to encode pending authorization: %w", err)
	}
	if err := m.writePrivateFile(m.pendingDeviceAuthorizationPath(), data); err != nil {
		return fmt.Errorf("failed to save pending authorization: %w", err)
	}
	return nil
}

// LoadPendingDeviceAuthorization returns the stored pending authorization, or
// nil when there is none or it has expired. An expired or unreadable one is
// removed, since nothing can redeem it.
func (m *Manager) LoadPendingDeviceAuthorization(now time.Time) (*PendingDeviceAuthorization, error) {
	data, err := os.ReadFile(m.pendingDeviceAuthorizationPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read pending authorization: %w", err)
	}
	var pending PendingDeviceAuthorization
	if err := json.Unmarshal(data, &pending); err != nil || pending.DeviceCode == "" || pending.RemainingAt(now) <= 0 {
		return nil, m.ClearPendingDeviceAuthorization()
	}
	return &pending, nil
}

// ClearPendingDeviceAuthorization forgets the stored pending authorization.
func (m *Manager) ClearPendingDeviceAuthorization() error {
	err := os.Remove(m.pendingDeviceAuthorizationPath())
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove pending authorization: %w", err)
	}
	return nil
}
