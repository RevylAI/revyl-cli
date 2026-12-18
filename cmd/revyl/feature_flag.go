package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/auth"
	"github.com/revyl/cli/internal/ui"
)

var featureFlagKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{2,62}$`)

func newFeatureFlagCommand() *cobra.Command {
	group := &cobra.Command{
		Use:   "feature-flag",
		Short: "See and manage Revyl Experiments for your organization",
		Long: `See the same Revyl previews as Settings > Experiments, not your app's launch variables.
Only Owners and Admins can make changes. Each change affects the whole organization.
If you belong to several organizations, your personal API key acts in the first
organization returned for your account. Check the organization shown by list.`,
		Example: `  revyl feature-flag list
  revyl feature-flag show atlas_compare_and_pr_review
  revyl feature-flag enable atlas_compare_and_pr_review --yes --json
  revyl feature-flag request-access tembo_integration --note "Pilot for our Android team"`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if jsonOutput, _ := cmd.Flags().GetBool("json"); len(args) == 0 && !jsonOutput {
				return cmd.Help()
			}
			return featureFlagUsageError(cmd, "Choose an Experiments command, such as 'revyl feature-flag list'")
		},
	}
	group.SetFlagErrorFunc(func(cmd *cobra.Command, _ error) error {
		if !cmd.Flags().Changed("json") && slices.Contains(os.Args[1:], "--json") {
			if err := cmd.Flags().Set("json", "true"); err != nil {
				return err
			}
		}
		return featureFlagUsageError(cmd, "Invalid flag or missing value")
	})
	for _, command := range []*cobra.Command{
		{Use: "list", Short: "List the Experiments you can see and the actions you can take"},
		{Use: "show <feature-flag-key>", Short: "Show what an Experiment changes, who set it and any access request"},
		{Use: "enable <feature-flag-key>", Short: "Turn on a self-serve Experiment for your whole organization"},
		{Use: "disable <feature-flag-key>", Short: "Turn off a self-serve Experiment, even while Revyl has it paused"},
		{Use: "request-access <feature-flag-key>", Short: "Request access from Revyl or show the pending request"},
		{Use: "withdraw-request <feature-flag-key>", Short: "Withdraw your organization's pending request"},
	} {
		switch command.Name() {
		case "enable":
			command.Flags().Bool("yes", false, "Skip confirmation (required without a terminal)")
		case "request-access":
			command.Flags().String("note", "", "Note for Revyl staff only (1 to 500 characters)")
		}
		command.RunE = runFeatureFlagCommand
		group.AddCommand(command)
	}
	return group
}

func runFeatureFlagCommand(cmd *cobra.Command, args []string) error {
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: "feature_flag"})
	if cmd.Name() == "list" {
		if len(args) != 0 {
			return featureFlagUsageError(cmd, "This command takes no arguments")
		}
	} else if len(args) != 1 || !featureFlagKeyPattern.MatchString(args[0]) {
		return featureFlagUsageError(cmd, "Pass one Experiment key from 'revyl feature-flag list'")
	}
	var note *string
	if cmd.Flags().Changed("note") {
		text, _ := cmd.Flags().GetString("note")
		text = strings.TrimSpace(text)
		if text == "" || !utf8.ValidString(text) || utf8.RuneCountInString(text) > 500 {
			return featureFlagUsageError(cmd, "Pass 1 to 500 characters for --note or omit it")
		}
		note = &text
	}
	yes, _ := cmd.Flags().GetBool("yes")
	if cmd.Name() == "enable" && !yes && !ui.IsInteractive() {
		return featureFlagUsageError(cmd, "Pass --yes to turn on an Experiment for your whole organization without a terminal")
	}
	token, err := getAPIKey()
	if err != nil {
		return err
	}
	client := api.NewClientWithDevMode(token, commandDevMode(cmd))
	jsonOutput, _ := cmd.Flags().GetBool("json")
	out := cmd.OutOrStdout()
	if cmd.Name() == "list" {
		catalog, raw, err := client.ListFeatureFlagCatalog(cmd.Context())
		if err != nil {
			return reportFeatureFlagFailure(cmd, err)
		}
		if catalog.OrganizationId == uuid.Nil || catalog.CatalogEntries == nil {
			return invalidFeatureFlagResponse(cmd)
		}
		recordFeatureFlagOutcome(cmd, "listed")
		if jsonOutput {
			return writeIndentedJSON(out, raw)
		}
		writeFeatureFlagOrganization(out, catalog.OrganizationName, catalog.OrganizationId)
		return writeFeatureFlagList(out, catalog.CatalogEntries)
	}

	detail, raw, err := client.GetFeatureFlagCatalogEntry(cmd.Context(), args[0])
	if err != nil {
		return reportFeatureFlagFailure(cmd, err)
	}
	if detail.OrganizationId == uuid.Nil || detail.CatalogEntry.FeatureFlagKey != args[0] {
		return invalidFeatureFlagResponse(cmd)
	}
	if !jsonOutput {
		writeFeatureFlagOrganization(out, detail.OrganizationName, detail.OrganizationId)
	}
	if cmd.Name() == "show" {
		recordFeatureFlagOutcome(cmd, "shown")
		if jsonOutput {
			return writeIndentedJSON(out, raw)
		}
		return writeFeatureFlagDetail(out, detail.CatalogEntry)
	}
	credentials, err := auth.NewManager().GetCredentials()
	if err != nil || credentials == nil || (credentials.APIKey != token && credentials.AccessToken != token) {
		return featureFlagErrorJSON{
			Error:    "Could not verify the current CLI sign-in",
			NextStep: "Check 'revyl auth status', then try again.",
		}.report(cmd, analytics.FailureClassAuth)
	}
	if saved := credentials.OrgID; saved != "" && !strings.EqualFold(saved, detail.OrganizationId.String()) {
		fmt.Fprintf(cmd.ErrOrStderr(), "Warning: your CLI login recorded organization %s. This command acts in %s.\n",
			escapeControlCharacters(saved), formatFeatureFlagOrganization(detail.OrganizationName, detail.OrganizationId))
	}
	return changeFeatureFlag(cmd, client, detail, yes, note)
}

func featureFlagSettingMatches(entry api.FeatureFlagCatalogEntry, enable bool) bool {
	if entry.CustomerExposure != "self_serve" || entry.IsManagedByRevyl || entry.UnavailableActionReason != nil {
		return false
	}
	setting := entry.OrganizationSetting
	if setting == nil || setting.ControlledBy != "organization" {
		return false
	}
	if enable {
		return setting.OrganizationSettingState == "on" && !entry.IsPausedByRevyl
	}
	return setting.OrganizationSettingState == "off"
}

func changeFeatureFlag(cmd *cobra.Command, client *api.Client, detail *api.FeatureFlagCatalogEntryResponse, yes bool, note *string) error {
	entry := detail.CatalogEntry
	if code := stringValue(entry.UnavailableActionReason); code == "feature_flag_change_requires_organization_admin" {
		reason := featureFlagRefusals[code]
		return featureFlagErrorJSON{
			Error:      reason.message,
			NextStep:   reason.nextStep,
			Code:       code,
			StatusCode: http.StatusForbidden,
		}.report(cmd, analytics.FailureClassAuth)
	}
	pending := entry.AccessRequest != nil && entry.AccessRequest.RequestStatus == "pending"
	unchanged := &api.FeatureFlagCustomerChangeResponse{}
	var (
		change  *api.FeatureFlagCustomerChangeResponse
		err     error
		outcome string
	)
	switch cmd.Name() {
	case "enable", "disable":
		enable := cmd.Name() == "enable"
		if featureFlagSettingMatches(entry, enable) {
			return writeFeatureFlagChange(cmd, unchanged, "Already set for your organization.", "unchanged")
		}
		if enable && !yes {
			prompt := fmt.Sprintf("Turn on %s for everyone in %s? %s",
				escapeControlCharacters(entry.Name), formatFeatureFlagOrganization(detail.OrganizationName, detail.OrganizationId),
				escapeControlCharacters(entry.WhatChangesForOrganization))
			confirmed, err := ui.PromptConfirm(prompt, false)
			if err != nil {
				return featureFlagUsageError(cmd, "Could not read confirmation. Try again in a terminal or pass --yes")
			}
			if !confirmed {
				return writeFeatureFlagChange(cmd, unchanged, "Canceled. Nothing changed.", "unchanged")
			}
		}
		outcome = "disabled"
		if enable {
			outcome = "enabled"
		}
		change, _, err = client.SetFeatureFlagOrganizationSetting(cmd.Context(), entry.FeatureFlagKey, enable)
	case "request-access":
		if pending {
			return writeFeatureFlagChange(cmd, unchanged, "Access already requested. No new request sent.\n"+formatFeatureFlagAccessRequest(entry.AccessRequest), "unchanged")
		}
		outcome = "access_requested"
		change, _, err = client.RequestFeatureFlagAccess(cmd.Context(), entry.FeatureFlagKey, note)
	case "withdraw-request":
		if !pending {
			return writeFeatureFlagChange(cmd, unchanged, "No pending request to withdraw.", "unchanged")
		}
		if entry.AccessRequest.AccessRequestId == uuid.Nil {
			return invalidFeatureFlagResponse(cmd)
		}
		outcome = "access_request_withdrawn"
		change, _, err = client.WithdrawFeatureFlagAccess(cmd.Context(), entry.FeatureFlagKey, entry.AccessRequest.AccessRequestId)
	}
	if err != nil {
		return reportFeatureFlagFailure(cmd, err)
	}
	if change.Committed != nil {
		for _, receipt := range change.Committed.Results {
			if receipt.FeatureFlagKey != entry.FeatureFlagKey {
				return invalidFeatureFlagResponse(cmd)
			}
		}
	}
	if !change.Changed {
		outcome = "unchanged"
	}
	return writeFeatureFlagChange(cmd, change, "", outcome)
}

func recordFeatureFlagOutcome(cmd *cobra.Command, status string) {
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: "feature_flag", DomainStatus: status})
}

var featureFlagRefusals = map[string]struct{ message, nextStep string }{
	"feature_flag_change_requires_organization_admin": {"Only organization Owners and Admins can change Experiments", "Ask an Owner or Admin of your organization."},
	"feature_flag_migration_in_progress":              {"Changes are temporarily unavailable", "Try again once the update finishes."},
	"feature_flag_managed_by_revyl":                   {"Set by Revyl", "Contact Revyl support to change this Experiment."},
	"feature_flag_paused_by_revyl":                    {"Paused by Revyl", "Wait for Revyl to resume this Experiment before turning it on."},
	"feature_flag_not_self_serve":                     {"This Experiment isn't self-serve", "Check 'revyl feature-flag list' and use 'revyl feature-flag request-access' if available."},
	"feature_flag_already_enabled":                    {"This Experiment is already on", "Check its status with 'revyl feature-flag show'."},
	"feature_flag_access_request_already_pending":     {"Access already requested", "Check the pending request with 'revyl feature-flag show'."},
	"feature_flag_access_request_not_pending":         {"This request is no longer pending", "Check the latest request with 'revyl feature-flag show'."},
}

type featureFlagErrorJSON struct {
	Error      string `json:"error"`
	StatusCode int    `json:"status_code,omitempty"`
	Code       string `json:"code,omitempty"`
	NextStep   string `json:"next_step"`
}

func featureFlagUsageError(cmd *cobra.Command, message string) error {
	return featureFlagErrorJSON{
		Error:    message,
		NextStep: "See '" + cmd.CommandPath() + " --help'.",
	}.report(cmd, analytics.FailureClassUsage)
}

func invalidFeatureFlagResponse(cmd *cobra.Command) error {
	return featureFlagErrorJSON{
		Error:    "Revyl did not confirm the organization or Experiment",
		NextStep: "Check 'revyl feature-flag list' before trying again.",
	}.report(cmd, analytics.FailureClassServer)
}

func reportFeatureFlagFailure(cmd *cobra.Command, cause error) error {
	failure := featureFlagErrorJSON{
		Error:    "Could not confirm the result with Revyl",
		NextStep: "Check your connection and the latest state with 'revyl feature-flag list' before trying again.",
	}
	var apiErr *api.APIError
	if errors.As(cause, &apiErr) {
		failure.StatusCode = apiErr.StatusCode
		if api.ProductApiErrorResponseCode(apiErr.Code).Valid() {
			failure.Code = apiErr.Code
		}
		reason, knownRefusal := featureFlagRefusals[apiErr.Code]
		switch {
		case apiErr.StatusCode >= http.StatusInternalServerError:
			failure.Error = "Experiments are temporarily unavailable"
		case knownRefusal:
			failure.Error, failure.NextStep = reason.message, reason.nextStep
		case apiErr.Code == "feature_flag_not_found":
			failure.Error = "Experiment not found"
			failure.NextStep = "Choose a key from 'revyl feature-flag list'."
		case apiErr.StatusCode == http.StatusNotFound && apiErr.Code == "":
			failure.Error = "This Revyl deployment doesn't support Experiments from the CLI yet"
			failure.NextStep = "Use Settings > Experiments or try again after this deployment updates."
		case apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden:
			failure.Error = "Your sign-in cannot access Experiments"
			failure.NextStep = "Check your account with 'revyl auth status' and sign in with 'revyl auth login'."
		case apiErr.StatusCode == http.StatusUnprocessableEntity:
			failure.Error = "Revyl could not accept this request"
			failure.NextStep = "Check the arguments with '" + cmd.CommandPath() + " --help'."
		}
	}
	return failure.report(cmd, analytics.FailureClassForError(cause))
}

func (failure featureFlagErrorJSON) report(cmd *cobra.Command, class analytics.FailureClass) error {
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		if err := writeIndentedJSON(cmd.OutOrStdout(), failure); err != nil {
			return err
		}
	}
	if _, refused := featureFlagRefusals[failure.Code]; refused && failure.StatusCode < http.StatusInternalServerError {
		message := fmt.Errorf("%s: %s (%s). %s", cmd.CommandPath(), failure.Error, failure.Code, failure.NextStep)
		completion := analytics.CommandCompletion{Domain: "feature_flag", DomainStatus: "refused", ExitCode: 2}
		analytics.SetCommandCompletion(cmd.Context(), completion)
		return &commandExitError{code: 2, err: analytics.CompletedWithExitCode(message, completion)}
	}
	message := fmt.Errorf("%s: %s. %s", cmd.CommandPath(), failure.Error, failure.NextStep)
	return analytics.WithSafeDiagnostic(analytics.WithFailureClass(message, class), failure.Error)
}

func formatFeatureFlagOrganization(name string, id uuid.UUID) string {
	if name == "" || strings.EqualFold(name, id.String()) {
		return id.String()
	}
	return fmt.Sprintf("%s (%s)", escapeControlCharacters(name), id)
}

func writeFeatureFlagOrganization(out io.Writer, name string, id uuid.UUID) {
	fmt.Fprintf(out, "Experiments for %s\n\n", formatFeatureFlagOrganization(name, id))
}

func isManagedAgentExperiment(entry api.FeatureFlagCatalogEntry) bool {
	return entry.IsManagedByRevyl && entry.FeatureFlagKey == "computer_use_agent_latency_preview"
}

func writeFeatureFlagList(out io.Writer, entries []api.FeatureFlagCatalogEntry) error {
	if len(entries) == 0 {
		_, err := fmt.Fprintln(out, "No Experiments are listed for this organization.")
		return err
	}
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "KEY\tSTATE\tYOUR ORGANIZATION\tACTIONS")
	for _, entry := range entries {
		state := "off"
		if entry.IsEnabled {
			state = "on"
		}
		if entry.IsPausedByRevyl {
			state = "off (paused by Revyl)"
		}
		var choices []string
		if isManagedAgentExperiment(entry) {
			state = "setting: " + state
			choices = append(choices, "Revyl's agent assignments take priority")
		} else if entry.IsManagedByRevyl {
			choices = append(choices, "set by Revyl")
		} else if setting := entry.OrganizationSetting; setting != nil {
			choices = append(choices, fmt.Sprintf("chose %s (%s)", setting.OrganizationSettingState, setting.SetAt.Format("2006-01-02")))
		}
		if request := entry.AccessRequest; request != nil {
			status := string(request.RequestStatus)
			if request.RequestStatus == "pending" {
				status = "requested"
			}
			choices = append(choices, "access "+status)
		}
		if len(choices) == 0 {
			choices = append(choices, "no choice saved")
		}
		var actions []string
		for _, action := range entry.AvailableActions {
			switch action {
			case "turn_on":
				actions = append(actions, "enable")
			case "turn_off":
				actions = append(actions, "disable")
			case "request_access":
				actions = append(actions, "request-access")
			case "withdraw_access_request":
				actions = append(actions, "withdraw-request")
			}
		}
		if len(actions) == 0 {
			text := "none"
			if reason, ok := featureFlagRefusals[stringValue(entry.UnavailableActionReason)]; ok {
				text += ": " + reason.message
			}
			actions = append(actions, text)
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", escapeControlCharacters(entry.FeatureFlagKey), state, escapeControlCharacters(strings.Join(choices, ", ")), strings.Join(actions, ", "))
	}
	return table.Flush()
}

func writeFeatureFlagDetail(out io.Writer, entry api.FeatureFlagCatalogEntry) error {
	fmt.Fprintf(out, "%s: %s\n\n", escapeControlCharacters(entry.Name), escapeControlCharacters(entry.Description))
	if err := writeFeatureFlagList(out, []api.FeatureFlagCatalogEntry{entry}); err != nil {
		return err
	}
	if isManagedAgentExperiment(entry) {
		fmt.Fprintln(out, "\nAgent selection: This setting does not override an agent assigned by Revyl. Contact support to change it.")
	} else {
		fmt.Fprintf(out, "\nWhat changes: %s\nHow to undo: %s\n", escapeControlCharacters(entry.WhatChangesForOrganization), escapeControlCharacters(entry.HowToUndo))
	}
	if setting := entry.OrganizationSetting; setting != nil {
		switch setting.SetBy.ActorKind {
		case "organization_admin":
			name := stringValue(setting.SetBy.DisplayName)
			if name == "" {
				name = "an organization Owner or Admin"
			}
			fmt.Fprintf(out, "Set by: %s\n", escapeControlCharacters(name))
		case "carried_over":
			fmt.Fprintln(out, "Carried over from your organization's earlier Experiments settings.")
		case "revyl":
			fmt.Fprintln(out, "Set by Revyl.")
		}
	}
	if request := entry.AccessRequest; request != nil {
		fmt.Fprintln(out, formatFeatureFlagAccessRequest(request))
		if request.RequestStatus == "declined" && request.MessageToOrganization != nil {
			fmt.Fprintf(out, "Message from Revyl: %s\n", escapeControlCharacters(*request.MessageToOrganization))
		}
	}
	return nil
}

func formatFeatureFlagAccessRequest(request *api.FeatureFlagCustomerAccessRequest) string {
	description := fmt.Sprintf("Access request: %s (%s), requested %s", escapeControlCharacters(string(request.RequestStatus)), request.AccessRequestId, request.RequestedAt.Format("2006-01-02"))
	if name := stringValue(request.RequestedByDisplayName); name != "" {
		description += " by " + escapeControlCharacters(name)
	}
	return description
}

func writeFeatureFlagChange(cmd *cobra.Command, change *api.FeatureFlagCustomerChangeResponse, message, outcome string) error {
	recordFeatureFlagOutcome(cmd, outcome)
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		return writeIndentedJSON(cmd.OutOrStdout(), change)
	}
	if message == "" {
		switch outcome {
		case "enabled":
			message = "Turned on for your organization."
		case "disabled":
			message = "Turned off for your organization."
		case "access_requested":
			message = "Requested access from Revyl."
		case "access_request_withdrawn":
			message = "Withdrew your organization's access request."
		case "unchanged":
			message = "Nothing changed."
		}
	}
	_, err := fmt.Fprintln(cmd.OutOrStdout(), message)
	return err
}
