package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
)

const (
	computerConnectionOpenTimeout  = 90 * time.Second
	computerConnectionRenewTimeout = 15 * time.Second
)

// OpenComputerSSHConnection starts an SSH server in a running Mac computer for
// one connection that admits only publicKey.
func (c *Client) OpenComputerSSHConnection(ctx context.Context, id uuid.UUID, publicKey string) (*ComputerSSHConnection, error) {
	response, err := c.doComputerMutationOnce(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/connections/ssh", id), ComputerSSHConnectionCreate{PublicKey: publicKey}, uuid.NewString(), computerConnectionOpenTimeout)
	body, err := readComputerBody(response, err)
	if err != nil {
		return nil, computerConnectionError(unsupportedComputerRoute(err, "SSH"))
	}
	var connection ComputerSSHConnection
	if response.StatusCode != http.StatusOK || validateComputerResponseSchema(body, "ComputerSSHConnection") != nil || decodeComputerJSON(body, &connection, "connection_id", "connect_url", "connect_token", "host_key") != nil {
		return nil, errComputerResponse
	}
	return &connection, nil
}

// RenewComputerConnection keeps a connection open for another lease; Revyl
// refuses it once this caller may no longer use the computer.
func (c *Client) RenewComputerConnection(ctx context.Context, id uuid.UUID, connectionID string) error {
	response, err := c.doComputerMutationOnce(ctx, fmt.Sprintf("/api/v1/computer-runs/%s/connections/%s/renew", id, url.PathEscape(connectionID)), nil, uuid.NewString(), computerConnectionRenewTimeout)
	_, err = readComputerBody(response, err)
	return err
}

// CloseComputerConnection ends a connection now instead of at its expiry.
func (c *Client) CloseComputerConnection(ctx context.Context, id uuid.UUID, connectionID string) error {
	response, err := c.doComputerRequestOnce(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/computer-runs/%s/connections/%s", id, url.PathEscape(connectionID)), nil, uuid.NewString(), computerConnectionRenewTimeout)
	if err != nil {
		return err
	}
	return response.Body.Close()
}

func computerConnectionError(err error) error {
	if errors.Is(err, ErrComputerOutcomeUnconfirmed) {
		return errors.New("Revyl didn't answer; check this machine's network and connect again")
	}
	var refusal *APIError
	if !errors.As(err, &refusal) {
		return err
	}
	switch refusal.Code {
	case "remote_access_not_enabled":
		refusal.Message = "SSH and desktop connections to computers aren't enabled for this organization"
		refusal.Hint = "Contact support@revyl.ai to turn them on."
	case "connection_limit":
		refusal.Message = "too many connections to this computer"
		refusal.Hint = "Up to 16 SSH and desktop connections can be open at once; close one, then connect again."
	case "connection_unavailable":
		refusal.Message = "Revyl couldn't open a connection to this computer right now"
		refusal.Hint = "Try again in a few seconds."
	case "forbidden":
		refusal.Message = "your role in this organization can't connect to its computers"
		refusal.Hint = "Ask an owner or admin for the Member role or higher."
	case "inaccessible":
		refusal.Message = "no computer with that ID is in this organization"
		refusal.Hint = "List them with revyl computer list."
	case "run_closed", "owner_unavailable":
		refusal.Message = "this computer isn't running"
		refusal.Hint = "Check it with revyl computer get; start a stopped persistent computer with revyl computer start."
	case "invalid_request":
		refusal.Message = "only Mac computers take SSH and desktop connections"
	}
	return err
}
