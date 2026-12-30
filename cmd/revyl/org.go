package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/agentstart"
	"github.com/revyl/cli/internal/auth"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/orgchoice"
	"github.com/revyl/cli/internal/ui"
)

// organizationChoiceError is why no organization could be chosen for `revyl
// mcp serve`, which reports it to its host instead of exiting.
var organizationChoiceError error

func newOrgCommand() *cobra.Command {
	switchCmd := &cobra.Command{
		Use:   "switch <name-or-id>",
		Short: "Choose the organization later commands act in",
		Long: `Choose the organization later commands act in.

--clear forgets the choice, so commands act where the login in use does.`,
		Example: `  revyl org switch Acme
  revyl org switch "Acme Mobile"
  revyl org switch --clear`,
		Args: cobra.MaximumNArgs(1),
		RunE: runOrgSwitch,
	}
	switchCmd.Flags().Bool("clear", false, "Forget the chosen organization")
	orgCmd := &cobra.Command{
		Use:   "org",
		Short: "List your organizations and choose the one to work in",
		Long: `List your organizations and choose the one to work in.

If you belong to one organization you never need this. If you belong to several,
commands act in the first of these that is set:
  1. --org <name-or-id>, for one command
  2. REVYL_ORG_ID=<id>, for a shell, a CI job or an MCP server
  3. the organization chosen with 'revyl org switch', for a saved login

An API key in REVYL_API_KEY doesn't follow 'revyl org switch'.

A login can work in all your organizations or in only one. When no saved login
works in an organization, 'revyl auth login --org <name-or-id>' adds one and
keeps the others.`,
	}
	orgCmd.AddCommand(
		&cobra.Command{
			Use:   "list",
			Short: "List the organizations your saved logins work in",
			Example: `  revyl org list
  revyl org list --json`,
			Args: cobra.NoArgs,
			RunE: runOrgList,
		},
		switchCmd,
	)
	return orgCmd
}

type orgListOutput struct {
	Organizations      []orgListEntry `json:"organizations"`
	OrganizationPinned bool           `json:"organization_pinned"`
}

type orgListEntry struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Role   string `json:"role,omitempty"`
	Active bool   `json:"active"`
}

func readOrganizations(cmd *cobra.Command, manager *auth.Manager) (*auth.OrganizationList, error) {
	if !isSignedIn() {
		return nil, agentstart.ErrNotAuthenticated
	}
	resolution, _ := manager.ResolveCredentials()
	orgchoice.SetEnvironmentKey(resolution.Source.IsEnvironmentKey())
	return manager.ListOrganizations(cmd.Context(), commandDevMode(cmd))
}

func runOrgList(cmd *cobra.Command, _ []string) error {
	manager := auth.NewManager()
	list, err := readOrganizations(cmd, manager)
	if err != nil {
		return err
	}
	if err := manager.CheckOtherLogins(cmd.Context(), commandDevMode(cmd), list); err != nil {
		return err
	}
	choice, chosenBy, err := configuredOrganization(cmd, manager, list)
	if err != nil {
		return err
	}
	output := orgListOutput{Organizations: []orgListEntry{}, OrganizationPinned: list.IsPinned}
	isAnyActive := false
	for _, access := range list.Organizations {
		isActive := access.IsActing && !list.IsChoiceNeeded
		if choice != "" {
			isActive = strings.EqualFold(access.ID, choice)
		}
		isAnyActive = isAnyActive || isActive
		output.Organizations = append(output.Organizations, orgListEntry{ID: access.ID, Name: access.Name, Role: access.Role, Active: isActive})
	}
	jsonOutput, _ := cmd.Flags().GetBool("json")
	if jsonOutput {
		if err := writeIndentedJSON(cmd.OutOrStdout(), output); err != nil {
			return err
		}
	} else {
		table := ui.NewTable("", "NAME", "ROLE", "ID")
		for _, organization := range output.Organizations {
			marker := ""
			if organization.Active {
				marker = "*"
			}
			table.AddRow(marker, organization.Name, organization.Role, organization.ID)
		}
		table.Render()
	}

	switch {
	case len(output.Organizations) == 0:
		ui.PrintInfo("You aren't in an organization yet. Create or join one at %s", config.GetAppURL(commandDevMode(cmd)))
	case choice != "" && !isAnyActive && list.IsEnvironmentKey:
		ui.PrintWarning("%s names %s, which this API key doesn't work in. Remove or correct it.", chosenBy, choice)
	case choice != "" && !isAnyActive:
		ui.PrintWarning("%s names %s, which none of your logins work in. Run 'revyl org switch <name>' to choose another, or 'revyl auth login --org %s' to add a login for it.", chosenBy, choice, choice)
	case !isAnyActive && len(output.Organizations) > 0 && list.IsEnvironmentKey:
		ui.PrintInfo("None is chosen yet. Add --org %s to a command, or set REVYL_ORG_ID=%s for all of them.", output.reference(0, list), output.Organizations[0].ID)
	case !isAnyActive && len(output.Organizations) > 0:
		ui.PrintInfo("None is chosen yet. Choose one with: revyl org switch %s", output.reference(0, list))
	case len(output.Organizations) > 1 && list.IsEnvironmentKey:
		ui.PrintDim("* is the one commands act in. Change it with --org <name> or REVYL_ORG_ID=<id>")
	case len(output.Organizations) > 1:
		ui.PrintDim("* is the one commands act in. Change it with: revyl org switch <name>")
	}
	switch {
	case list.IsPinned && list.IsEnvironmentKey:
		ui.PrintDim("Missing one? This API key works in one organization only.")
	case list.IsPinned && len(list.Organizations) > 1:
		ui.PrintDim("Missing one? Add it with: revyl auth login --org <name>")
	case list.IsPinned:
		ui.PrintDim("Missing one? This login works in one organization only. Add another with: revyl auth login --org <name>")
	}
	return nil
}

func (o orgListOutput) reference(index int, list *auth.OrganizationList) string {
	return list.Organizations[index].Reference(list.All())
}

// configuredOrganization is the ID of the organization --org, REVYL_ORG_ID or
// 'revyl org switch' names, and which of them named it.
func configuredOrganization(cmd *cobra.Command, manager *auth.Manager, list *auth.OrganizationList) (id, chosenBy string, err error) {
	if reference, isGiven := organizationFlag(cmd); isGiven {
		organization, err := findOrganization(list, reference)
		if err != nil {
			return "", "", err
		}
		return organization.ID, "--org", nil
	}
	if value := strings.TrimSpace(os.Getenv(orgchoice.EnvironmentVariable)); value != "" {
		return value, orgchoice.EnvironmentVariable, nil
	}
	if switched := manager.SwitchedOrganization(); switched != nil && !list.IsEnvironmentKey {
		return switched.ID, "'revyl org switch'", nil
	}
	return "", "", nil
}

func organizationFlag(cmd *cobra.Command) (reference string, isGiven bool) {
	flag := cmd.Flags().Lookup("org")
	if flag == nil || !flag.Changed {
		return "", false
	}
	return strings.TrimSpace(flag.Value.String()), true
}

func findOrganization(list *auth.OrganizationList, reference string) (*orgchoice.Organization, error) {
	organization, err := list.Find(reference)
	if err != nil || organization != nil {
		return organization, err
	}
	names := make([]string, 0, len(list.Organizations))
	for _, access := range list.Organizations {
		names = append(names, access.Reference(list.All()))
	}
	if list.IsEnvironmentKey {
		return nil, fmt.Errorf("this API key works in %s, not in %q; remove or correct --org", strings.Join(names, ", "), reference)
	}
	return nil, fmt.Errorf("no saved login works in %q; your logins work in %s\nTo add a login for it: revyl auth login --org %s",
		reference, strings.Join(names, ", "), quoteCLIRecoveryArgument(reference))
}

func runOrgSwitch(cmd *cobra.Command, args []string) error {
	manager := auth.NewManager()
	if isClear, _ := cmd.Flags().GetBool("clear"); isClear {
		return clearOrganization(cmd, manager, args)
	}
	list, err := readOrganizations(cmd, manager)
	if err != nil {
		return err
	}
	if list.IsEnvironmentKey {
		return environmentKeySwitchError(manager, list)
	}
	if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
		lines := []string{"name the organization to switch to:"}
		for _, access := range list.Organizations {
			lines = append(lines, "  revyl org switch "+access.Reference(list.All()))
		}
		return errors.New(strings.Join(lines, "\n"))
	}
	organization, err := findOrganization(list, args[0])
	if err != nil {
		return err
	}
	previous := organizationBeforeSwitch(manager)
	if err := manager.SwitchOrganization(*organization); err != nil {
		return err
	}
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		return writeIndentedJSON(cmd.OutOrStdout(), organization)
	}
	ui.PrintSuccess("Now working in %s", organization)
	if previous.ID != "" && !strings.EqualFold(previous.ID, organization.ID) {
		ui.PrintInfo("Agents already running through `revyl mcp serve` stay in %s until you restart them.", previous.DisplayName())
	}
	if value := strings.TrimSpace(os.Getenv(orgchoice.EnvironmentVariable)); value != "" && !strings.EqualFold(value, organization.ID) {
		ui.PrintWarning("REVYL_ORG_ID is set to %s and still wins in this shell. To use the switch: unset REVYL_ORG_ID", value)
	}
	return nil
}

func organizationBeforeSwitch(manager *auth.Manager) orgchoice.Organization {
	if switched := manager.SwitchedOrganization(); switched != nil {
		return *switched
	}
	if stored := manager.StoredOrganizations(); len(stored) > 0 {
		return stored[0]
	}
	return orgchoice.Organization{}
}

func clearOrganization(cmd *cobra.Command, manager *auth.Manager, args []string) error {
	if len(args) > 0 {
		return usageErrorf("--clear forgets the chosen organization, so leave out %q", args[0])
	}
	organization, err := manager.ClearSwitchedOrganization()
	if err != nil {
		return err
	}
	if commandJSONRequested(cmd) {
		return writeIndentedJSON(cmd.OutOrStdout(), map[string]bool{"cleared": true})
	}
	ui.PrintSuccess("No organization is chosen now")
	if organization != nil {
		ui.PrintInfo("Your saved login acts in %s", organization)
	}
	if os.Getenv(orgchoice.EnvironmentVariable) != "" {
		ui.PrintWarning("REVYL_ORG_ID is still set and chooses one in this shell. To clear it too: unset REVYL_ORG_ID")
	}
	return nil
}

// environmentKeySwitchError says how to choose the organization of an API key
// from the environment, which a switch would not affect.
func environmentKeySwitchError(manager *auth.Manager, list *auth.OrganizationList) error {
	lines := []string{"the API key in use comes from the environment, so it doesn't follow 'revyl org switch'"}
	if list.IsPinned && len(list.Organizations) == 1 {
		lines[0] += "; it works in " + list.Organizations[0].Reference(list.All()) + " only"
	} else {
		lines = append(lines, "Choose its organization with --org on one command, or REVYL_ORG_ID for all of them:")
		for _, access := range list.Organizations {
			lines = append(lines, "  "+access.EnvironmentKeyChoice(list.All()))
		}
	}
	if auth.EnvironmentAPIKeyValue() != "" && len(manager.StoredOrganizations()) > 0 {
		lines = append(lines, "To switch your saved login instead, run 'unset REVYL_API_KEY' first")
	}
	return errors.New(strings.Join(lines, "\n"))
}

// chooseOrganization applies the organization this command was told to act in.
// Commands that manage logins or only touch this machine choose none.
func chooseOrganization(cmd *cobra.Command) error {
	switch cmd.CommandPath() {
	case "revyl auth login", "revyl auth logout", "revyl auth persist-cloud-env":
		return nil
	}
	topLevel := cmd
	for topLevel.HasParent() && topLevel.Parent().HasParent() {
		topLevel = topLevel.Parent()
	}
	switch topLevel.Name() {
	case "org", "version", "completion", "help", "docs", "schema", "upgrade", "skill":
		return nil
	}

	manager := auth.NewManager()
	orgchoice.SetSavedLogins(manager.StoredOrganizations())
	environmentKeyOrganizations = sync.OnceValue(func() *auth.OrganizationList {
		ctx, cancel := context.WithTimeout(cmd.Context(), 3*time.Second)
		defer cancel()
		list, err := manager.ListOrganizations(ctx, commandDevMode(cmd))
		if err != nil {
			return &auth.OrganizationList{}
		}
		return list
	})
	orgchoice.SetEnvironmentKeyLimit(func() (orgchoice.Organization, bool) {
		if list := environmentKeyOrganizations(); list.IsPinned && len(list.Organizations) == 1 {
			return list.Organizations[0].Organization, true
		}
		return orgchoice.Organization{}, false
	})
	reference, isGiven := organizationFlag(cmd)
	if !isGiven {
		return manager.ChooseDefaultOrganization()
	}
	id, isID := auth.OrganizationID(reference)
	if !isID {
		if reference == "" {
			return errors.New("--org needs an organization's name or ID; 'revyl org list' shows yours")
		}
		if !isSignedIn() {
			return nil
		}
		if cmd == mcpServeCmd {
			if refusal := mcpProxyCredentialRefusal(cmd); refusal != "" {
				return errors.New(refusal)
			}
		}
		list, err := manager.ListOrganizations(cmd.Context(), commandDevMode(cmd))
		if err != nil {
			return err
		}
		organization, err := findOrganization(list, reference)
		if err != nil {
			return err
		}
		id = organization.ID
		if err := manager.ChooseOrganization(*organization); err != nil {
			return err
		}
	} else if err := manager.ChooseOrganizationID(id); err != nil {
		return err
	}
	return os.Setenv(orgchoice.EnvironmentVariable, id)
}

// environmentKeyOrganizations asks the server, once, where the API key from the
// environment works. The list is empty when it can't be read.
var environmentKeyOrganizations = func() *auth.OrganizationList { return &auth.OrganizationList{} }

// announceOrganizationOfWrites says once, before or as a command first changes
// something, which organization it acts in. Someone with one login who chose
// nothing sees nothing new. An API key from the environment doesn't show whose
// it is, so its organization is named too, except on each device action.
func announceOrganizationOfWrites(cmd *cobra.Command) {
	isEnvironmentKeyNamed := orgchoice.IsEnvironmentKey() && !isDeviceAction(cmd)
	if ui.IsQuietMode() || !isOrganizationChoiceMade() && !isEnvironmentKeyNamed {
		return
	}
	stored := auth.NewManager().StoredOrganizations()
	orgchoice.AnnounceFirstWrite(func(organization orgchoice.Organization) {
		if organization.ID == "" {
			return
		}
		for _, known := range stored {
			if organization.Name == "" && strings.EqualFold(known.ID, organization.ID) {
				organization = known
			}
		}
		ui.PrintInfo("Organization: %s", organization)
	})
}

func nameEnvironmentKeyOrganization(organization orgchoice.Organization) orgchoice.Organization {
	if known, _ := environmentKeyOrganizations().Find(organization.ID); known != nil {
		return *known
	}
	return organization
}

func isDeviceAction(cmd *cobra.Command) bool {
	path := strings.Fields(cmd.CommandPath())
	return len(path) > 2 && (path[1] == "device" || path[1] == "computer") && path[2] != "start"
}

// isOrganizationChoiceMade reports whether this person chose an organization or
// has saved logins for several, so output should say which one it is about.
func isOrganizationChoiceMade() bool {
	_, isChosen := orgchoice.Chosen()
	return isChosen || len(orgchoice.SavedLogins()) > 1
}

// organizationToName is the organization in use when output should name it, or
// fallback.
func organizationToName(fallback string) string {
	organization, isKnown := orgchoice.InUse()
	if !isKnown || !isOrganizationChoiceMade() {
		return fallback
	}
	if organization.Name == "" && orgchoice.IsEnvironmentKey() {
		return nameEnvironmentKeyOrganization(organization).DisplayName()
	}
	return organization.DisplayName()
}
