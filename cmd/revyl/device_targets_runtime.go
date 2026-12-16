package main

import (
	"context"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicetargets"
)

// loadCommandDeviceTargetCatalog resolves the best available target catalog for
// a CLI command, preferring the live backend matrix and falling back to the
// embedded generated catalog. A signed-in command reads its organization's
// catalog, which includes the preview runtimes the organization may use.
//
// Parameters:
//   - ctx: Context for cancellation
//   - cmd: Cobra command providing backend/dev flag context
//
// Returns:
//   - *devicetargets.Catalog: Live-backed catalog when available, otherwise the embedded fallback
func loadCommandDeviceTargetCatalog(
	ctx context.Context,
	cmd *cobra.Command,
) *devicetargets.Catalog {
	client, err := newDeviceAPIClient(cmd)
	if err != nil {
		devMode, _ := cmd.Flags().GetBool("dev")
		client = api.NewClientWithDevMode("", devMode)
	}
	return devicetargets.LoadCatalog(ctx, client)
}
