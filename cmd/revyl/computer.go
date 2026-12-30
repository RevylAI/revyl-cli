package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/checkoutdefinitions"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/schema"
	"github.com/revyl/cli/internal/sessionprofile"
	"github.com/revyl/cli/internal/ui"
)

var computerStopReleaseWait = time.Minute

const computerSessionProfileFlagUsage = "Session profile from .revyl/config.yaml to run on the Mac before you use it (waits until it finishes); default: the checkout's session.default_profile; none for no profile"

// computerSessionProfileWait is how long create waits by default for a
// computer to start and its session profile to finish.
const computerSessionProfileWait = 10 * time.Minute

// computerCreateWait is how long create --wait waits by default: longer than the
// two minutes a start may wait for a host, so its outcome arrives first.
const computerCreateWait = 3 * time.Minute

const computerHostFlagUsage = "Internal Revyl-staff host pin: run only on the host with this label; the server refuses other organizations"

func addComputerHostFlag(command *cobra.Command) {
	command.Flags().String("host", "", computerHostFlagUsage)
	_ = command.Flags().MarkHidden("host")
}

func computerHostFlag(cmd *cobra.Command) (string, error) {
	host, _ := cmd.Flags().GetString("host")
	if host != "" && !api.ValidComputerHostLabel(host) {
		return "", errors.New("--host must be " + api.ComputerHostLabelRule)
	}
	return host, nil
}

const computerSessionProfileUnsupportedHint = "This Revyl backend doesn't support session profiles on computers yet; start the computer without --session-profile."

type computerInvocation struct {
	ComputerSessionID string `json:"computer_session_id,omitempty"`
	RequestID         string `json:"request_id,omitempty"`
	OperationID       string `json:"operation_id,omitempty"`
	Status            string `json:"status,omitempty"`
	Error             string `json:"error,omitempty"`
	BillingURL        string `json:"billing_url,omitempty"`
	BillingAction     string `json:"billing_action,omitempty"`
	api.NoFreeMinutes
	NextStep           string `json:"next_step,omitempty"`
	ErrorCode          string `json:"error_code,omitempty"`
	waited             bool
	createdDisplay     *api.ComputerDisplaySize
	sessionProfile     string
	sessionProfilePick sessionprofile.PickSource
	sessionScriptSent  bool
	execOptions        bool
	addressedByName    bool
	fileKind           string
	readMaxBytes       int
	readFileSizeBytes  *int
	streamedJSON       bool
	createRefused      bool
	sku                string
	startFailure       string
}

type computerPerformanceResult struct {
	Page      *api.ComputerPerformancePage
	Watch     bool
	EndReason string
}

func newComputerCommand() *cobra.Command {
	command := &cobra.Command{
		Use: "computer", Short: "Start, use and stop cloud computers",
		Long: `A computer is a cloud Mac you start, drive and stop. Run revyl computer
with no arguments to see your running computers.

  revyl computer create --wait              start a Mac and wait until it is active
  revyl computer list                       your organization's newest computers
  revyl computer get ID                     its state and latest steps
  revyl computer stop ID                    stop it

Drive it (x and y are screenshot pixels):
  revyl computer screenshot ID --out s.png
  revyl computer ax ID                      the window's elements and their frames
  revyl computer click ID --target "the Save button" --out s.png   act, then save the screen, in one call
  revyl computer type ID --text hello
  revyl computer key ID --key cmd+space
  revyl computer exec ID -- uname -a        run a program on it

Also: skus, extend, hosting, inference, sessions, report, export, files, process, and for
persistent computers start, delete, rename and snapshot; each has --help.
--json prints machine-readable output; a failure prints error and, when Revyl named one, error_code.

macOS computers come with Pro: revyl billing add-card unlocks them.
Agents running on the Mac itself read /opt/revyl/computer-guide.md there.`,
		RunE: runComputerOverview,
	}
	command.PersistentFlags().Bool("json", false, "Output JSON; binary fields use URL-safe base64")
	command.SetFlagErrorFunc(computerFlagError)
	command.SetUsageTemplate(strings.Replace(command.UsageTemplate(), "Global Flags:\n{{.InheritedFlags.FlagUsages | trimTrailingWhitespaces}}", "Global flags: --json (machine-readable output), --intent, -q/--quiet, --debug, -C/--chdir", 1))
	create := &cobra.Command{Use: "create", Short: "Start a computer"}
	create.Flags().String("os", "macos", "Computer OS")
	create.Flags().String("id", "", "Proposed computer UUID (generated once when omitted)")
	create.Flags().String("display", "", "Display size in pixels as WIDTHxHEIGHT, fixed at boot: even width 800-1920 and even height 600-1080 (default 1280x800)")
	create.Flags().Duration("timeout", 0, "Lifetime from creation (the API's timeout_seconds), whole seconds from 1m (9m for a persistent computer) up to the server's cap, 72h today (default 2h)")
	create.Flags().Bool("wait", false, "Wait until the computer is active; exits non-zero if it ends or is still starting at --wait-timeout")
	create.Flags().Duration("wait-timeout", computerCreateWait, "How long --wait waits, counted from the create request (1s-30m); 10m by default with --session-profile")
	create.Flags().String("session-profile", "", computerSessionProfileFlagUsage)
	create.Flags().Bool(fromCheckoutFlagName, true, "Send the session profile's definition and script from this checkout, uncommitted changes included; false lets Revyl read them, and the project's default profile, from Git, or the definition and default from the last revyl config push when the project's configuration isn't managed in Git")
	create.Flags().String("branch", "", "Git branch the session profile reads from Git, at its head; a branch the repository doesn't have fails the create (default: this checkout's Git branch, else the repository's default branch)")
	create.Flags().String("commit", "", "Exact commit the session profile reads from Git and checks out instead of a branch: a full or short SHA, or a tag, which this checkout's Git resolves; a commit the repository doesn't have fails the create")
	create.MarkFlagsMutuallyExclusive("branch", "commit")
	create.Flags().Bool("persistent", false, "Keep the whole disk when it stops or reaches its lifetime end, so it can start again under the same ID")
	create.Flags().String("from-snapshot", "", "Create a persistent computer whose disk starts as this snapshot's (ID or name), with --os the snapshot's computer's; it does not take the snapshot's computer's --inference, so pass --inference again for that")
	create.Flags().Bool("inference", false, "Place the computer on a host with its own vision model loaded, so instruction, validation and extract run on it (macOS only)")
	create.Flags().String("sku", "", "Place the computer only on a host of this SKU, such as m5-pro-48gb; one ending in -inference runs its own vision model, which leaves the guest less memory. revyl computer skus lists the SKUs hosts serve (macOS only; default: any host)")
	create.Flags().String("name", "", "With --persistent or --from-snapshot: a name unique among your organization's live computers, which start, get, stop and delete take in place of the ID")
	create.Flags().StringArray("label", nil, "With --persistent or --from-snapshot: a KEY=VALUE label, repeatable; list --persistent --label filters on it")
	addComputerHostFlag(create)
	create.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
			if len(args) != 0 {
				return nil, errors.New("computer create does not accept positional arguments")
			}
			osName, _ := cmd.Flags().GetString("os")
			fromSnapshot, _ := cmd.Flags().GetString("from-snapshot")
			if cmd.Flags().Changed("from-snapshot") {
				if !api.ValidComputerSnapshotReference(fromSnapshot) {
					return nil, errors.New("--from-snapshot requires a snapshot ID or name")
				}
			}
			if osName != "macos" && osName != "linux" {
				return nil, errors.New("--os must be macos or linux")
			}
			persistent, _ := cmd.Flags().GetBool("persistent")
			inference, _ := cmd.Flags().GetBool("inference")
			if inference && osName != "macos" {
				return nil, errors.New("--inference requires --os macos")
			}
			sku, _ := cmd.Flags().GetString("sku")
			if cmd.Flags().Changed("sku") {
				if osName != "macos" {
					return nil, errors.New("--sku requires --os macos")
				}
				if !api.ValidComputerSku(sku) {
					return nil, errors.New("--sku must be " + api.ComputerSkuRule + "; revyl computer skus lists them")
				}
			}
			name, _ := cmd.Flags().GetString("name")
			labelFlags, _ := cmd.Flags().GetStringArray("label")
			labels, err := computerLabels(labelFlags)
			if err != nil {
				return nil, err
			}
			if (cmd.Flags().Changed("name") || labels != nil) && !persistent && fromSnapshot == "" {
				return nil, errors.New("--name and --label require --persistent or --from-snapshot")
			}
			if cmd.Flags().Changed("name") && !api.ValidComputerName(name) {
				return nil, errors.New("--name must be " + api.ComputerNameRule)
			}
			explicitWait, _ := cmd.Flags().GetBool("wait")
			waitTimeout, _ := cmd.Flags().GetDuration("wait-timeout")
			profile, err := computerSessionProfileRequest(cmd, osName)
			if err != nil {
				return nil, err
			}
			runsProfile := profile.Runs()
			if runsProfile && !cmd.Flags().Changed("wait-timeout") {
				waitTimeout = computerSessionProfileWait
			}
			wait := explicitWait || runsProfile
			if cmd.Flags().Changed("wait-timeout") && !wait {
				return nil, errors.New("--wait-timeout requires --wait")
			}
			if waitTimeout < time.Second || waitTimeout > 30*time.Minute {
				return nil, errors.New("--wait-timeout must be from 1s to 30m")
			}
			displayText, _ := cmd.Flags().GetString("display")
			display, err := computerDisplaySize(displayText)
			if err != nil {
				return nil, err
			}
			var timeoutSeconds *int
			if cmd.Flags().Changed("timeout") {
				if explicitWait && !cmd.Flags().Changed("wait-timeout") {
					return nil, errors.New("--timeout now sets the computer's lifetime, not how long --wait waits; pass --wait-timeout to bound --wait, alongside --timeout only if you meant a lifetime")
				}
				lifetime, _ := cmd.Flags().GetDuration("timeout")
				seconds, err := computerLifetimeSeconds(lifetime)
				if err != nil {
					return nil, err
				}
				timeoutSeconds = &seconds
			}
			host, err := computerHostFlag(cmd)
			if err != nil {
				return nil, err
			}
			idText, _ := cmd.Flags().GetString("id")
			id, err := computerUUIDOrNew(idText)
			if err != nil {
				return nil, err
			}
			request := api.ComputerRunCreate{ComputerSessionId: id, Os: api.ComputerRunCreateOs(osName), Display: display, TimeoutSeconds: timeoutSeconds}
			if profile.Instruction != nil {
				request.SessionProfile = &api.SessionProfileInstruction{Instruction: profile.Instruction.Instruction}
				if profile.Instruction.Name != "" {
					request.SessionProfile.Name = &profile.Instruction.Name
				}
			}
			if persistent {
				request.Persistent = &persistent
			}
			if fromSnapshot != "" {
				request.FromSnapshot = &fromSnapshot
			}
			if inference {
				request.Inference = &inference
			}
			if sku != "" {
				request.Sku = &sku
				invocation.sku = sku
			}
			if name != "" {
				request.Name = &name
			}
			if labels != nil {
				wireLabels := make(map[string]interface{}, len(labels))
				for key, value := range labels {
					wireLabels[key] = value
				}
				request.Labels = &wireLabels
			}
			request.SessionProfileSource, request.SessionProfileFiles = profile.Source, profile.Files
			if runsProfile {
				invocation.sessionProfilePick, invocation.sessionProfile, invocation.sessionScriptSent = profile.Pick, profile.Name(), profile.SendsScript()
			}
			invocation.ComputerSessionID = id.String()
			invocation.createdDisplay = display
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			if err := profile.RequireHostedRun(cmd.Context(), client); err != nil {
				return nil, err
			}
			ctx := cmd.Context()
			var createWait time.Duration
			if wait {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, waitTimeout)
				defer cancel()
				createWait = waitTimeout
			}
			report, err := client.CreateComputerRunOnHostWaiting(ctx, request, host, createWait)
			if invocation.createRefused = computerCreateRefused(err); !invocation.createRefused {
				fmt.Fprintf(cmd.ErrOrStderr(), "computer_session_id=%s\n", id)
			}
			var refusal *api.APIError
			if request.SessionProfile != nil && errors.As(err, &refusal) && refusal.Code == "invalid_request" && refusal.Hint == "" {
				refusal.Hint = computerSessionProfileUnsupportedHint
			}
			if errors.As(err, &refusal) && refusal.Code == "repository_branch_not_found" && refusal.Hint == "" && !cmd.Flags().Changed("branch") {
				refusal.Hint = "create reads this checkout's Git branch; pass --branch or --commit to read another"
			}
			if request.Sku != nil && errors.As(err, &refusal) && refusal.Code == "invalid_request" && refusal.Hint == "" {
				refusal.Hint = "This Revyl backend may not accept --sku yet; create the computer without --sku."
			}
			if errors.As(err, &refusal) && refusal.RefusalReason == api.ComputerNoHostReason {
				fmt.Fprintf(cmd.ErrOrStderr(), "computer_session_id=%s was not created; don't look it up\n", id)
				if idText == "" {
					invocation.ComputerSessionID = ""
				}
			}
			if jsonOutput, _ := cmd.Flags().GetBool("json"); !jsonOutput && errors.As(err, &refusal) {
				switch refusal.Code {
				case "computer_limit":
					if refusal.DeviceLimit == nil || refusal.DevicesInUse == nil {
						refusal.Message = computerLimitMessage
					}
				case "computer_not_enabled":
					refusal.Message = computerNotEnabledMessage(osName, refusal)
				case "display_unsupported":
					refusal.Message = computerDisplayUnsupportedMessage
				case "runtime_unavailable":
					refusal.Message, refusal.Hint = computerNoCapacityMessage, computerNoCapacityNextStep
				}
			}
			if err == nil && report.SessionProfile != nil && report.SessionProfile.MissingGitBranchName != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "Git has no branch %q, so session profile %s reads the repository's default branch instead\n", *report.SessionProfile.MissingGitBranchName, report.SessionProfile.Name)
			}
			if err != nil || !wait {
				return report, err
			}
			invocation.waited = true
			if api.InspectComputerReport(*report).State == "starting" {
				fmt.Fprintln(cmd.ErrOrStderr(), "waiting for the computer to become active")
			}
			if report.SessionProfile != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "waiting for session profile %s to finish on the computer\n", report.SessionProfile.Name)
			}
			report, err = client.AwaitComputerRunStarted(ctx, report)
			if err == nil && cmd.Context().Err() != nil {
				return nil, cmd.Context().Err()
			}
			return report, err
		})
	}
	command.AddCommand(create)
	listComputers := &cobra.Command{Use: "list", Short: "Show your organization's newest computers"}
	listComputers.Flags().Int("limit", 25, fmt.Sprintf("How many computers to show (1-%d)", api.ComputerListMaxLimit))
	listComputers.Flags().Bool("persistent", false, "Show persistent computers, stopped ones included")
	listComputers.Flags().String("name", "", "With --persistent: only the computer with this name")
	listComputers.Flags().StringArray("label", nil, "With --persistent: only computers carrying this KEY=VALUE label; repeat to require more")
	listComputers.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(*computerInvocation) (any, error) {
			if len(args) != 0 {
				return nil, errors.New("computer list does not accept positional arguments")
			}
			limit, _ := cmd.Flags().GetInt("limit")
			persistent, _ := cmd.Flags().GetBool("persistent")
			name, _ := cmd.Flags().GetString("name")
			labelFlags, _ := cmd.Flags().GetStringArray("label")
			labels, err := computerLabels(labelFlags)
			if err != nil {
				return nil, err
			}
			if (name != "" || labels != nil) && !persistent {
				return nil, errors.New("--name and --label require --persistent")
			}
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			if persistent {
				return client.FindPersistentComputers(cmd.Context(), limit, 0, name, labels)
			}
			return client.ListComputerRuns(cmd.Context(), limit)
		})
	}
	command.AddCommand(listComputers)
	current := &cobra.Command{
		Use:   "current",
		Short: "Show the computer this shell runs inside",
		Long: `Inside a Revyl computer, where REVYL_COMPUTER_ID names it, show that computer:
its ID, state and expiry, and viewer_url, its session page in the Revyl app,
where signed-in members of its organization watch it live. The link carries no
credential.

The key an agent inside a computer holds may read only that computer, so use
this there rather than revyl computer list.`,
		Example: "  revyl computer current --json",
	}
	current.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
			if len(args) != 0 {
				return nil, errors.New("computer current does not accept positional arguments")
			}
			value := strings.TrimSpace(os.Getenv("REVYL_COMPUTER_ID"))
			if value == "" {
				return nil, errors.New("computer current runs inside a Revyl computer, where REVYL_COMPUTER_ID names it; elsewhere, use revyl computer list")
			}
			id, err := parseComputerUUID(value)
			if err != nil {
				return nil, fmt.Errorf("REVYL_COMPUTER_ID: %w", err)
			}
			invocation.ComputerSessionID = id.String()
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			viewerURL := organizationSessionLink(commandDevMode(cmd), id.String())
			summary, err := client.GetComputerRunSummary(cmd.Context(), id)
			var refusal *api.APIError
			if errors.As(err, &refusal) && refusal.StatusCode == http.StatusNotFound && refusal.Code == "" {
				refusal.Message = "this Revyl server doesn't report a computer to its own guest yet"
				refusal.Hint = "This computer is " + id.String() + "; its session page is " + viewerURL + "."
			}
			if err != nil {
				return nil, err
			}
			return &computerCurrentResult{ComputerRunSummary: *summary, ViewerURL: viewerURL}, nil
		})
	}
	command.AddCommand(current)
	skus := &cobra.Command{Use: "skus", Short: "List the macOS host SKUs computers can be created on now", Long: `List the macOS host SKUs that hosts serve right now, smallest guest memory
first, with the memory and vCPUs a computer's guest gets on each. Pass one to
revyl computer create --sku. A SKU ending in -inference is a host that runs its
own vision model (revyl computer create --inference), which leaves the guest
less memory. A persistent computer keeps its SKU on every start.`}
	skus.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(*computerInvocation) (any, error) {
			if len(args) != 0 {
				return nil, errors.New("computer skus does not accept positional arguments")
			}
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			return client.ListComputerSkus(cmd.Context())
		})
	}
	command.AddCommand(skus)
	start := &cobra.Command{Use: "start C1", Short: "Boot a stopped persistent computer from its saved disk", Long: "Boot a stopped persistent computer from its saved disk as a new run.\n\n" + computerPersistentHelp}
	start.Flags().String("display", "", "Display size in pixels as WIDTHxHEIGHT, fixed at boot: even width 800-1920 and even height 600-1080 (default 1280x800)")
	start.Flags().Duration("timeout", 0, "Lifetime of the new run from the start (the API's timeout_seconds), whole seconds from 9m up to the server's cap, 72h today (default 2h): it starts saving its disk 3m before it ends")
	start.Flags().Bool("no-inference", false, "Start this run without a host model even though the computer was created with --inference, when no host with one is up; later starts ask for it again")
	start.Flags().Bool("wait", false, "Wait until the computer is running; exits non-zero if it is not by --wait-timeout")
	start.Flags().Duration("wait-timeout", 20*time.Minute, "How long --wait waits (1s-30m); a start that restores its disk on another Mac can take over 15 minutes")
	addComputerHostFlag(start)
	start.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
			if len(args) != 1 {
				return nil, errors.New("computer start requires exactly one computer UUID or name")
			}
			reference, err := parseComputerReference(args[0])
			if err != nil {
				return nil, err
			}
			invocation.ComputerSessionID = reference.ID.String()
			if reference.Name != "" {
				invocation.ComputerSessionID, invocation.addressedByName = "", true
			}
			wait, timeout, err := computerWaitFlags(cmd)
			if err != nil {
				return nil, err
			}
			displayText, _ := cmd.Flags().GetString("display")
			display, err := computerDisplaySize(displayText)
			if err != nil {
				return nil, err
			}
			host, err := computerHostFlag(cmd)
			if err != nil {
				return nil, err
			}
			request := api.PersistentComputerStartRequest{Display: display}
			request.WithoutInference, _ = cmd.Flags().GetBool("no-inference")
			if cmd.Flags().Changed("timeout") {
				lifetime, _ := cmd.Flags().GetDuration("timeout")
				seconds, err := computerLifetimeSeconds(lifetime)
				if err != nil {
					return nil, err
				}
				request.TimeoutSeconds = &seconds
			}
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			ctx := cmd.Context()
			if wait {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
			status, err := client.StartComputerByReferenceOnHost(ctx, reference, request, host)
			if wait {
				status, err = retryStartWhileLastStopSettles(ctx, cmd, status, err, func() (*api.PersistentComputerStatus, error) {
					return client.StartComputerByReferenceOnHost(ctx, reference, request, host)
				})
			}
			if err == nil {
				invocation.ComputerSessionID = status.ComputerId.String()
			}
			if err != nil || !wait {
				return status, err
			}
			started, err := awaitPersistentComputerStart(ctx, cmd, client, invocation, status)
			var neverStarted *api.ComputerNeverStartedError
			if errors.As(err, &neverStarted) {
				err = fmt.Errorf("%w. %s", err, computerFailureText(*neverStarted.Run.FailureReason, neverStarted.Run.Inference != nil))
			}
			if err == nil && status.State == api.PersistentComputerStatusStateStarting && started.State == api.PersistentComputerStatusStateStopped {
				if run, readErr := client.GetComputerRun(ctx, started.RunSessionId); readErr == nil && run.FailureReason != nil {
					invocation.startFailure = ". " + computerFailureText(*run.FailureReason, run.Inference != nil)
				}
			}
			return started, err
		})
	}
	command.AddCommand(start)
	deleteComputer := &cobra.Command{Use: "delete C1", Short: "Delete a persistent computer and its saved disk", Long: "Delete a persistent computer and its saved disk for good. A running computer\nis stopped first, which saves its disk as any stop does, and that save is deleted\ntoo. Its snapshots stay: each keeps the save it names\nuntil you delete the snapshot.\n\n" + computerPersistentHelp}
	deleteComputer.Flags().Bool("yes", false, "Delete without asking; required when not run in a terminal")
	deleteComputer.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
			if len(args) != 1 {
				return nil, errors.New("computer delete requires exactly one computer UUID or name")
			}
			reference, err := parseComputerReference(args[0])
			if err != nil {
				return nil, err
			}
			invocation.ComputerSessionID = reference.ID.String()
			if reference.Name != "" {
				invocation.ComputerSessionID, invocation.addressedByName = "", true
			}
			if yes, _ := cmd.Flags().GetBool("yes"); !yes {
				if !ui.IsInputTTY() {
					return nil, errors.New("computer delete removes the saved disk for good; pass --yes to confirm")
				}
				confirmed, err := ui.PromptConfirm(fmt.Sprintf("Delete computer %s and its saved disk? This can't be undone.", reference), false)
				if err != nil || !confirmed {
					return nil, errors.New("computer delete canceled; nothing was deleted")
				}
			}
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			if err := client.DeleteComputerByReference(cmd.Context(), reference); err != nil {
				return nil, err
			}
			result := &computerDeleteResult{State: "deleted", Name: reference.Name}
			if reference.Name == "" {
				result.ComputerID = reference.ID.String()
			}
			return result, nil
		})
	}
	command.AddCommand(deleteComputer)
	rename := &cobra.Command{Use: "rename C1 [NAME]", Short: "Name, rename or unname a persistent computer", Long: "Set a persistent computer's name, which start, get, stop and delete take in\nplace of its ID. Names are unique among your organization's live computers;\ndeleting a computer frees its name. --clear removes the name.\n\n  revyl computer rename C1 build-mac\n  revyl computer rename build-mac ci-mac\n  revyl computer rename ci-mac --clear"}
	rename.Flags().Bool("clear", false, "Remove the computer's name")
	rename.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
			clear, _ := cmd.Flags().GetBool("clear")
			if clear && len(args) != 1 || !clear && len(args) != 2 {
				return nil, errors.New("computer rename takes a computer UUID or name and a new name, or --clear")
			}
			reference, err := parseComputerReference(args[0])
			if err != nil {
				return nil, err
			}
			var name *string
			if !clear {
				if !api.ValidComputerName(args[1]) {
					return nil, errors.New("the new name must be " + api.ComputerNameRule)
				}
				name = &args[1]
			}
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			status, err := client.RenameComputer(cmd.Context(), reference, name)
			if err == nil {
				invocation.ComputerSessionID = status.ComputerId.String()
			}
			return status, err
		})
	}
	command.AddCommand(rename)
	command.AddCommand(newComputerSnapshotCommand())
	extend := &cobra.Command{Use: "extend C1", Short: "Keep a running computer alive longer"}
	extend.Flags().Duration("timeout", 0, "Keep it running at least this long from now (the API's timeout_seconds), whole seconds from 1m; never past the server's cap from creation, 72h today")
	extend.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
			if len(args) != 1 {
				return nil, errors.New("computer command requires exactly one computer UUID or name")
			}
			id, err := resolveComputerID(cmd, invocation, args[0])
			if err != nil {
				return nil, err
			}
			invocation.ComputerSessionID = id.String()
			lifetime, _ := cmd.Flags().GetDuration("timeout")
			seconds, err := computerLifetimeSeconds(lifetime)
			if err != nil {
				return nil, err
			}
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			report, err := client.ExtendComputerRun(cmd.Context(), id, seconds)
			var refusal *api.APIError
			if jsonOutput, _ := cmd.Flags().GetBool("json"); !jsonOutput && errors.As(err, &refusal) && refusal.Code == "extend_unsupported" {
				refusal.Message = computerExtendUnsupportedMessage
			}
			return report, err
		})
	}
	command.AddCommand(extend)
	leafShorts := map[string]string{
		"get": "Show a computer's state and steps", "stop": "Stop a computer", "report": "Print a computer report (JSON, ATIF or performance)",
		"hosting": "Show which app-session platforms a running computer can host", "sessions": "List the app sessions hosted inside a computer",
	}
	for _, action := range []string{"get", "stop", "report", "hosting", "sessions"} {
		leaf := &cobra.Command{Use: action + " C1", Short: leafShorts[action]}
		if action == "get" {
			leaf.Flags().Bool("full", false, fmt.Sprintf("Show every step and whole commands, not the last %d steps with commands cut at %d characters", computerDetailStepLimit, computerDetailCommandRunes))
		}
		if action == "sessions" {
			leaf.Flags().Int("limit", 25, fmt.Sprintf("How many sessions to show (1-%d)", api.ComputerListMaxLimit))
		}
		if action == "stop" {
			leaf.Flags().Bool("wait", false, "On a persistent computer, wait until its disk is saved, or its start ends; exits non-zero if it is not stopped by --wait-timeout")
			leaf.Flags().Duration("wait-timeout", 10*time.Minute, "How long --wait waits for the disk to be saved (1s-30m)")
		}
		if action == "report" {
			leaf.Long = `Read a computer report as JSON, ATIF or performance statistics.

Performance prints whole-run latest/min/average/max statistics. Add --watch to
poll new samples; --json prints one API page per line while watching.
Live samples require host release r3.36 or later.

Watch exits 0 after reading the ended computer's saved report, or after a 10s
grace when no performance was saved. Timeout exits 124; Ctrl-C exits 130.
--watch, --interval and --timeout require --format performance; --interval and
--timeout also require --watch.`
			leaf.Flags().String("format", "json", "Report format: json, atif or performance")
			schema.SetFlagValues(leaf.Flags(), "format", "json", "atif", "performance")
			leaf.Flags().Bool("watch", false, "Poll performance samples until the computer ends")
			leaf.Flags().Duration("interval", 5*time.Second, "Performance poll interval (2s-60s)")
			leaf.Flags().Duration("timeout", 10*time.Minute, "Performance watch timeout (1s-2h)")
		}
		leaf.RunE = func(cmd *cobra.Command, args []string) error {
			return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
				if len(args) != 1 {
					return nil, errors.New("computer command requires exactly one computer UUID or name")
				}
				id, err := resolveComputerID(cmd, invocation, args[0])
				if err != nil {
					return nil, err
				}
				invocation.ComputerSessionID = id.String()
				if action == "report" {
					if err := validateComputerReportFlags(cmd); err != nil {
						return nil, err
					}
				}
				client, err := computerClient(cmd)
				if err != nil {
					return nil, err
				}
				switch action {
				case "get":
					return client.GetComputerRun(cmd.Context(), id)
				case "hosting":
					return client.GetComputerHostingInUse(cmd.Context(), id)
				case "sessions":
					limit, _ := cmd.Flags().GetInt("limit")
					return client.ListComputerSessions(cmd.Context(), id, limit)
				case "stop":
					wait, timeout, err := computerWaitFlags(cmd)
					if err != nil {
						return nil, err
					}
					report, persistent, err := client.StopComputerRun(cmd.Context(), id)
					if err == nil && persistent != nil {
						if !wait {
							return persistent, nil
						}
						ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
						defer cancel()
						waitText := "waiting for the computer's disk to be saved"
						if persistent.State == api.PersistentComputerStatusStateStarting {
							waitText = "waiting for the computer's start to end"
						}
						stopped, err := awaitPersistentComputer(ctx, cmd, client, invocation, persistent, waitText, api.PersistentComputerStatusStateStopping, api.PersistentComputerStatusStateStarting)
						var neverStarted *api.ComputerNeverStartedError
						if errors.As(err, &neverStarted) {
							report, _, err = client.StopComputerRun(ctx, id)
							return report, err
						}
						return stopped, err
					}
					if err != nil || !api.ComputerRunUnsettled(*report) {
						return report, err
					}
					fmt.Fprintln(cmd.ErrOrStderr(), "waiting for the computer's release to be confirmed")
					ctx, cancel := context.WithTimeout(cmd.Context(), computerStopReleaseWait)
					defer cancel()
					report, err = client.AwaitComputerRunSettled(ctx, report)
					if err == nil && cmd.Context().Err() != nil {
						return nil, cmd.Context().Err()
					}
					return report, err
				default:
					format, _ := cmd.Flags().GetString("format")
					watch, _ := cmd.Flags().GetBool("watch")
					interval, _ := cmd.Flags().GetDuration("interval")
					timeout, _ := cmd.Flags().GetDuration("timeout")
					if format == "performance" {
						return readComputerPerformance(cmd, client, id, watch, interval, timeout)
					}
					if format == "atif" {
						return client.GetComputerATIF(cmd.Context(), id)
					}
					return client.GetComputerReport(cmd.Context(), id)
				}
			})
		}
		command.AddCommand(leaf)
	}
	export := &cobra.Command{Use: "export C1", Short: "Download a computer as a Harbor trial bundle"}
	export.Flags().String("format", "harbor", "Export format: harbor")
	export.Flags().String("out", "", "Destination file (default ./revyl-computer-<id>.zip)")
	export.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
			if len(args) != 1 {
				return nil, errors.New("computer export requires exactly one computer UUID or name")
			}
			id, err := resolveComputerID(cmd, invocation, args[0])
			if err != nil {
				return nil, err
			}
			invocation.ComputerSessionID = id.String()
			format, _ := cmd.Flags().GetString("format")
			if format != "harbor" {
				return nil, errors.New("export format must be harbor")
			}
			path, _ := cmd.Flags().GetString("out")
			if path == "" {
				path = "./revyl-computer-" + id.String() + ".zip"
			}
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			return saveComputerHarbor(cmd.Context(), client, id, path)
		})
	}
	command.AddCommand(export)
	operation := &cobra.Command{Use: "operation", Short: "Inspect an existing operation without dispatching", RunE: computerHelp}
	getOperation := &cobra.Command{Use: "get C1 O1", Short: "Get the retained result or explicit pending state"}
	getOperation.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
			if len(args) != 2 {
				return nil, errors.New("operation get requires a computer UUID or name and an operation UUID")
			}
			id, err := resolveComputerID(cmd, invocation, args[0])
			if err != nil {
				return nil, err
			}
			operationID, err := parseComputerUUID(args[1])
			if err != nil {
				return nil, err
			}
			invocation.ComputerSessionID, invocation.OperationID = id.String(), operationID.String()
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			result, err := client.GetComputerOperation(cmd.Context(), id, operationID)
			if err != nil {
				return nil, err
			}
			if result == nil {
				invocation.Status = "pending"
				return invocation, nil
			}
			return result, nil
		})
	}
	operation.AddCommand(getOperation)
	command.AddCommand(operation)
	exec := newComputerOperationCommand("exec C1 -- PROGRAM [ARG...]", "Execute structured argv inside the selected computer", "exec")
	exec.Flags().String("stdin", "", "Read stdin from a local file or -: up to 16384 bytes with argv, or 1 MiB when streaming")
	exec.Flags().Bool("stream", false, "Print stdout and stderr as the command runs (default when stdout is a terminal and --json is not set); with --json, print each stream event as a JSON line")
	exec.Flags().Bool("no-stream", false, "Print output only once the command ends")
	exec.MarkFlagsMutuallyExclusive("stream", "no-stream")
	exec.Flags().String("cwd", "", "Working directory: absolute, or relative to /Users/computer/workspace (default)")
	exec.Flags().StringArray("env", nil, "Set NAME=VALUE in the command's environment, or NAME to copy a local variable without printing it (repeatable)")
	exec.Flags().Lookup("timeout").Usage = "Command timeout (1ms-60m); timeout does not imply rollback"
	command.AddCommand(exec)
	files := &cobra.Command{Use: "files", Short: "Read, write or stat bounded guest-relative files", RunE: computerHelp}
	read := newComputerOperationCommand("read C1 PATH", "Read bounded file bytes", "file_read")
	read.Flags().Int("max-bytes", api.ComputerMaxOutputBytes, fmt.Sprintf("Maximum bytes returned (1-%d)", api.ComputerMaxOutputBytes))
	write := newComputerOperationCommand("write C1 PATH", "Write bounded file bytes", "file_write")
	write.Flags().String("from", "", "Read local input from a file or - (required)")
	files.AddCommand(read, write, newComputerOperationCommand("stat C1 PATH", "Read typed file metadata", "file_stat"))
	command.AddCommand(files)
	addComputerFileTransferCommands(command)
	process := &cobra.Command{Use: "process", Short: "Inspect and terminate only run-owned process handles", RunE: computerHelp}
	list := newComputerOperationCommand("list C1", "List run-owned process handles", "process_list")
	list.Flags().Int("max-items", api.ComputerMaxItems, "Maximum process handles (1-64)")
	process.AddCommand(list, newComputerOperationCommand("inspect C1 HANDLE", "Inspect one run-owned process handle", "process_inspect"), newComputerOperationCommand("terminate C1 HANDLE", "Terminate one run-owned process handle", "process_terminate"))
	command.AddCommand(process)
	command.AddCommand(newComputerTunnelCommand())
	command.AddCommand(newComputerSSHCommands()...)
	addComputerScreenCommands(command)
	addComputerViewCommand(command)
	addComputerStepCommands(command)
	command.AddCommand(newComputerAudioCommand())
	command.AddCommand(newComputerInferenceCommand())
	return command
}

const computerAccountLaunchAgents = "/Users/computer/Library/LaunchAgents"

const computerPersistentHelp = `Persistent computers are included in paid plans; an organization on the Free
plan gets persistent_computers_not_enabled. An organization keeps at most 100 snapshots unless
Revyl raised its limit.
A persistent computer (create --persistent, macOS only) keeps one ID for life.
create --name NAME, or rename, gives it a name unique among your
organization's live computers, which start, get, stop and delete take in place
of the ID; deleting it frees the name. create --label KEY=VALUE labels it, and
list --persistent --name or --label finds it again.
Stop saves its whole disk on the Mac it runs on: files, brew installs and other
system changes; stop --wait waits until that save is confirmed. Memory and
running processes do not survive, so a start is a cold boot of a new run from
that disk, with the serial number and hardware UUID the computer had before.
A save is on that Mac first and is then copied off it right away at
a capped rate of about one minute per GB the disk changed since its last
copy, so a save with several GB of new data takes 10 minutes or more: list
and get show a stopped computer as "saved on host" until the copy is done and
"saved off host" after.
Until then, losing that Mac loses the save, and a start on that Mac boots from
its local disk while the copy goes on. A start runs on the Mac holding the save
while it is online, waiting to start like a create when it is busy. When that
Mac is offline, a save copied off host starts on another Mac, and one still
only on its host fails with saved_disk_unavailable. If a start never becomes
active, the computer is stopped again with its disk unchanged; when that start
was on the Mac holding a save not yet copied off, later starts fail with
saved_disk_unavailable until the copy is done, then start on another Mac. A saved disk is
kept until you delete the computer. Some saves still end: one made by an older
Mac runtime ends 30 days after it was made, and one whose stop could not ready
the disk ends with the sign-in window the computer was created with. Start
refuses such a save with saved_disk_expired once it ends sooner than the longest
a started run can last. Reaching its lifetime end also stops a computer and keeps
its disk. Only delete removes the disk; deleting a computer leaves its
snapshots, and each keeps the save it names until you delete the snapshot.`

func printComputerOperationsLeftWarning(operationsLeft int) {
	const nextSteps = "To go on, stop and start the computer if it is persistent, or create a new one."
	if operationsLeft == 0 {
		ui.PrintWarning("This run of the computer has no commands left; only a small number of file reads and downloads still work. Download the files you need now with revyl computer download. " + nextSteps)
		return
	}
	ui.PrintWarning("Commands and file operations left in this run of the computer: %d. After that only a small number of file reads and downloads still work. Download the files you need now with revyl computer download, and pack a folder into one archive while commands still run. "+nextSteps, operationsLeft)
}

const computerStartRunConflict = "This computer's last run hasn't finished stopping: its Mac may still be finishing the stop, which takes up to a minute, or Revyl may still be recording the disk its Mac saved. When that report is delayed this usually clears within 15 minutes, but a computer with no save off host to fall back on can wait until 15 minutes after the longest that run could have lasted. The disk is kept; try start again shortly, check it with revyl computer get, or remove it with revyl computer delete, which still works."

var computerPersistentRefusals = map[string]string{
	"persistent_computers_not_enabled": "Persistent computers need a paid plan. Upgrade this organization's plan to use them.",
	"computer_not_persistent":          "This computer isn't persistent. Only computers created with --persistent can start from a saved disk and be deleted.",
	"saved_disk_unavailable":           "The Mac holding this computer's saved disk is offline and the save isn't copied off it yet, or no Mac can start it right now. The disk stays saved; try start again later.",
	"saved_disk_expired":               "This computer's saved disk has reached its end: it was made by an older Mac runtime, which kept saves 30 days, or by a stop that could not ready the disk. Delete it, then create a new computer.",
	"computer_not_stopped":             "Only a stopped computer can be snapshotted. Stop it with revyl computer stop --wait, then save the snapshot.",
	"saved_disk_not_durable":           "This computer's save is still only on its Mac. Wait until revyl computer get shows it saved off host, then save the snapshot.",
	"snapshot_name_taken":              "Your organization already has a snapshot with this name. Pick another name, or delete the old snapshot first.",
	"computer_name_taken":              "Another live computer in your organization has this name. Start that computer by its name, or pick another name.",
	"snapshot_expired":                 "This snapshot's saved disk has reached its end, so it can't start a computer: it was made by an older Mac runtime, which kept saves 30 days, or by a stop that could not ready the disk. Save a new snapshot of a recently stopped computer.",
	"persistent_computer_limit":        "Your organization has as many persistent computers as it may keep. Delete one you no longer need, then try again.",
	"snapshot_limit":                   "Your organization has as many snapshots as it may keep. Delete one you no longer need, then save again.",
}

const computerSnapshotHelp = `Snapshots need persistent computers, which are included in paid plans: an
organization on the Free plan gets persistent_computers_not_enabled.
A snapshot names a stopped persistent computer's current saved disk once it is
saved off host, under a name unique in your organization. It copies nothing,
so it is ready at once. create --from-snapshot S1 creates a new persistent
macOS computer whose disk starts as the snapshot's. Files on that disk,
secrets stored in them included, and the login keychain carry over, so anyone
in your organization who can create computers can use what it holds. Items in
the data-protection keychain (Apple Account, iCloud, Internet Accounts and
Safari's saved passwords) are tied to the original computer's hardware
identity, so the new computer can't read them. Website sign-ins may also come
up signed out: many sites, Revyl's included, replace a browser's session token
each time it is used, so once the snapshotted computer, or another computer
made from the snapshot, has used that session, a new computer from the
snapshot opens the site signed out. Sign in again after creating it, or use a
session profile that signs in.
A snapshot lasts until you delete it or the save it names ends (expires_at;
see revyl computer start --help), even after its computer starts again or is
deleted. Deleting a snapshot never changes a computer already created from it.`

func newComputerSnapshotCommand() *cobra.Command {
	command := &cobra.Command{Use: "snapshot", Short: "Save, list, show and delete snapshots of stopped persistent computers", Long: computerSnapshotHelp, RunE: computerHelp}
	save := &cobra.Command{Use: "save C1 --name NAME [--description TEXT]", Short: "Save a stopped persistent computer's saved disk as a named snapshot", Long: computerSnapshotHelp}
	save.Flags().String("name", "", "Snapshot name: 1-64 letters, digits, '.', '_' or '-', starting with a letter or digit")
	save.Flags().StringP("description", "d", "", fmt.Sprintf("What the snapshot holds, so others can tell snapshots apart (optional, up to %d characters)", api.ComputerSnapshotDescriptionMaxChars))
	save.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
			if len(args) != 1 {
				return nil, errors.New("computer snapshot save requires exactly one computer UUID or name")
			}
			id, err := resolveComputerID(cmd, invocation, args[0])
			if err != nil {
				return nil, err
			}
			invocation.ComputerSessionID = id.String()
			name, _ := cmd.Flags().GetString("name")
			description, _ := cmd.Flags().GetString("description")
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			return client.SaveComputerSnapshot(cmd.Context(), id, name, description)
		})
	}
	list := &cobra.Command{Use: "list", Short: "Show your organization's newest snapshots"}
	list.Flags().Int("limit", 25, fmt.Sprintf("How many snapshots to show (1-%d)", api.ComputerListMaxLimit))
	list.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(*computerInvocation) (any, error) {
			if len(args) != 0 {
				return nil, errors.New("computer snapshot list does not accept positional arguments")
			}
			limit, _ := cmd.Flags().GetInt("limit")
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			return client.ListComputerSnapshots(cmd.Context(), limit, 0)
		})
	}
	get := &cobra.Command{Use: "get S1", Short: "Show one snapshot by ID or name"}
	get.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(*computerInvocation) (any, error) {
			if len(args) != 1 {
				return nil, errors.New("computer snapshot get requires exactly one snapshot ID or name")
			}
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			return client.GetComputerSnapshot(cmd.Context(), args[0])
		})
	}
	deleteSnapshot := &cobra.Command{Use: "delete S1", Short: "Delete one snapshot by ID or name", Long: "Delete one snapshot by ID or name. Computers already created from it keep\ntheir own disks."}
	deleteSnapshot.Flags().Bool("yes", false, "Delete without asking; required when not run in a terminal")
	deleteSnapshot.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(*computerInvocation) (any, error) {
			if len(args) != 1 {
				return nil, errors.New("computer snapshot delete requires exactly one snapshot ID or name")
			}
			reference := args[0]
			if yes, _ := cmd.Flags().GetBool("yes"); !yes {
				if !ui.IsInputTTY() {
					return nil, errors.New("computer snapshot delete can't be undone; pass --yes to confirm")
				}
				confirmed, err := ui.PromptConfirm(fmt.Sprintf("Delete snapshot %s? This can't be undone.", reference), false)
				if err != nil || !confirmed {
					return nil, errors.New("computer snapshot delete canceled; nothing was deleted")
				}
			}
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			if err := client.DeleteComputerSnapshot(cmd.Context(), reference); err != nil {
				return nil, err
			}
			return &computerSnapshotDeleteResult{Snapshot: reference, State: "deleted"}, nil
		})
	}
	command.AddCommand(save, list, get, deleteSnapshot)
	return command
}

type computerSnapshotDeleteResult struct {
	Snapshot string `json:"snapshot"`
	State    string `json:"state"`
}

// computerCurrentResult is the computer a guest runs inside, with its
// credential-free session page.
type computerCurrentResult struct {
	api.ComputerRunSummary
	ViewerURL string `json:"viewer_url"`
}

type computerDeleteResult struct {
	ComputerID string `json:"computer_id,omitempty"`
	Name       string `json:"name,omitempty"`
	State      string `json:"state"`
}

// awaitPersistentComputer waits until ctx ends while a persistent computer is
// still in a waiting state, returning its latest status.
func awaitPersistentComputer(ctx context.Context, cmd *cobra.Command, client *api.Client, invocation *computerInvocation, status *api.PersistentComputerStatus, waitText string, waiting ...api.PersistentComputerStatusState) (*api.PersistentComputerStatus, error) {
	invocation.waited = true
	if slices.Contains(waiting, status.State) {
		fmt.Fprintln(cmd.ErrOrStderr(), waitText)
	}
	status, err := client.AwaitPersistentComputer(ctx, status, waiting...)
	if err == nil && cmd.Context().Err() != nil {
		return nil, cmd.Context().Err()
	}
	return status, err
}

// awaitPersistentComputerStart waits until ctx ends while a persistent
// computer is starting, on its first run or one that replaced it.
func awaitPersistentComputerStart(ctx context.Context, cmd *cobra.Command, client *api.Client, invocation *computerInvocation, status *api.PersistentComputerStatus) (*api.PersistentComputerStatus, error) {
	invocation.waited = true
	alreadyRunning := status.AlreadyRunning
	if status.State == api.PersistentComputerStatusStateStarting {
		fmt.Fprintln(cmd.ErrOrStderr(), "waiting for the computer to become active")
	}
	status, err := client.AwaitPersistentComputerStart(ctx, status)
	if err == nil && cmd.Context().Err() != nil {
		return nil, cmd.Context().Err()
	}
	if err == nil && status != nil && alreadyRunning != nil {
		status.AlreadyRunning = alreadyRunning
	}
	return status, err
}

// A start is refused as run_conflict while the computer's last run settles:
// its Mac finishing the stop, or that Mac paused until the save is copied off
// it. A refused start changes nothing, so --wait retries it until its
// --wait-timeout, and computerStartSettleWindow bounds a context without one.
// The retry waits the refusal's Retry-After, the end of the backend's hold,
// and computerStartSettleInterval only for a refusal without one.
var computerStartSettleWindow, computerStartSettleInterval = 90 * time.Second, 5 * time.Second

func retryStartWhileLastStopSettles(ctx context.Context, cmd *cobra.Command, status *api.PersistentComputerStatus, err error, start func() (*api.PersistentComputerStatus, error)) (*api.PersistentComputerStatus, error) {
	deadline, bounded := ctx.Deadline()
	if !bounded {
		deadline = time.Now().Add(computerStartSettleWindow)
	}
	announced := false
	for {
		var refusal *api.APIError
		if !errors.As(err, &refusal) || refusal.Code != "run_conflict" {
			return status, err
		}
		wait, ok := computerStartSettleWait(refusal.RetryAfter, time.Until(deadline))
		if !ok {
			return status, err
		}
		if !announced {
			fmt.Fprintln(cmd.ErrOrStderr(), "waiting for the computer's last stop to finish on its Mac")
			announced = true
		}
		select {
		case <-ctx.Done():
			return status, err
		case <-time.After(wait):
		}
		status, err = start()
	}
}

// computerStartSettleWait is how long to wait before retrying a settling
// start, and false when the retry would land past the settle window.
func computerStartSettleWait(retryAfter, remaining time.Duration) (time.Duration, bool) {
	wait := computerStartSettleInterval
	if retryAfter > 0 {
		wait = retryAfter
	}
	return wait, remaining > 0 && wait <= remaining
}

// computerWaitFlags reads --wait and its --wait-timeout, which needs --wait.
func computerWaitFlags(cmd *cobra.Command) (bool, time.Duration, error) {
	wait, _ := cmd.Flags().GetBool("wait")
	waitTimeout, _ := cmd.Flags().GetDuration("wait-timeout")
	if cmd.Flags().Changed("wait-timeout") && !wait {
		return false, 0, errors.New("--wait-timeout requires --wait")
	}
	if waitTimeout < time.Second || waitTimeout > 30*time.Minute {
		return false, 0, errors.New("--wait-timeout must be from 1s to 30m")
	}
	return wait, waitTimeout, nil
}

// runComputerOverview answers a bare revyl computer with the running
// computers; signed out, it shows help as before.
func runComputerOverview(cmd *cobra.Command, args []string) error {
	client, err := computerClient(cmd)
	if len(args) != 0 || err != nil {
		return computerHelp(cmd, args)
	}
	return runComputerCommand(cmd, func(*computerInvocation) (any, error) {
		return client.ListComputerRuns(cmd.Context(), 25)
	})
}

func computerHelp(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return cmd.Help()
	}
	return runComputerCommand(cmd, func(*computerInvocation) (any, error) { return nil, errors.New("unknown computer command; use --help") })
}

var computerFlagValueError = regexp.MustCompile(`for "(--[a-z0-9-]+)" flag`)

// computerFlagError names the flag without echoing its value, which may be
// text to type or an environment variable.
func computerFlagError(cmd *cobra.Command, err error) error {
	message := err.Error()
	for _, prefix := range []string{"unknown flag: ", "unknown shorthand flag: "} {
		if strings.HasPrefix(message, prefix) {
			return fmt.Errorf("unknown flag %s; use --help", strings.Fields(strings.TrimPrefix(message, prefix))[0])
		}
	}
	for _, match := range computerFlagValueError.FindAllStringSubmatch(message, -1) {
		if cmd.Flags().Lookup(strings.TrimLeft(match[1], "-")) != nil {
			return fmt.Errorf("invalid value for %s; use --help", match[1])
		}
	}
	if start := strings.Index(message, "flag needs an argument: "); start >= 0 {
		return fmt.Errorf("%s; use --help", message[start:])
	}
	return errors.New("invalid computer flags; use --help")
}

func printComputerNextSteps(cmd *cobra.Command, id string, running bool) {
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		return
	}
	if !running {
		ui.PrintNextSteps([]ui.NextStep{{Label: "Start one:", Command: "revyl computer create --wait"}})
		return
	}
	ui.PrintNextSteps([]ui.NextStep{
		{Label: "See the screen:", Command: fmt.Sprintf("revyl computer screenshot %s --out screen.png", id)},
		{Label: "Act and see the result:", Command: fmt.Sprintf("revyl computer click %s --target \"the Save button\" --out screen.png", id)},
		{Label: "Stop it when done:", Command: fmt.Sprintf("revyl computer stop %s", id)},
	})
}

func printComputerNotReadyStep(cmd *cobra.Command, id string) {
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		return
	}
	ui.PrintNextSteps([]ui.NextStep{{Label: "It is still starting; check until it is ready:", Command: "revyl computer get " + id}})
}

// printComputerListNextSteps points at a usable computer first, then one
// still starting, then one still holding a device slot, and offers create only
// when the page holds every computer and none of them is in use.
func printComputerListNextSteps(cmd *cobra.Command, list *api.ComputerRunListResponse) {
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		return
	}
	for _, computer := range list.Computers {
		if computer.State == "active" {
			printComputerNextSteps(cmd, computer.ComputerSessionId.String(), true)
			return
		}
	}
	for _, computer := range list.Computers {
		if computer.State == "starting" {
			printComputerNotReadyStep(cmd, computer.ComputerSessionId.String())
			return
		}
	}
	for _, computer := range list.Computers {
		if computer.Release != api.ComputerRunSummaryReleaseConfirmed {
			ui.PrintNextSteps([]ui.NextStep{{Label: "It still holds a device slot; free it:", Command: "revyl computer stop " + computer.ComputerSessionId.String()}})
			return
		}
	}
	if list.Total > len(list.Computers) {
		ui.PrintNextSteps([]ui.NextStep{{Label: "Look further back:", Command: fmt.Sprintf("revyl computer list --limit %d", api.ComputerListMaxLimit)}})
		return
	}
	printComputerNextSteps(cmd, "", false)
}

func newComputerOperationCommand(use, short, kind string) *cobra.Command {
	command := &cobra.Command{Use: use, Short: short}
	command.Flags().Duration("timeout", 30*time.Second, "Operation timeout (1ms-5m); timeout does not imply rollback")
	command.Flags().String("request-id", "", "Stable request UUID (generated once when omitted; never retried automatically)")
	command.RunE = func(cmd *cobra.Command, args []string) error {
		return runComputerCommand(cmd, func(invocation *computerInvocation) (any, error) {
			if len(args) == 0 {
				return nil, errors.New("an explicit computer UUID or name is required")
			}
			id, err := resolveComputerID(cmd, invocation, args[0])
			if err != nil {
				return nil, err
			}
			invocation.ComputerSessionID = id.String()
			requestText, _ := cmd.Flags().GetString("request-id")
			requestID, err := computerUUIDOrNew(requestText)
			if err != nil {
				return nil, err
			}
			invocation.RequestID, invocation.OperationID = requestID.String(), api.ComputerOperationID(id, requestID).String()
			duration, _ := cmd.Flags().GetDuration("timeout")
			maxTimeout, maxText := 5*time.Minute, "5m"
			if kind == "exec" {
				maxTimeout, maxText = time.Hour, "60m"
			}
			if duration < time.Millisecond || duration > maxTimeout || duration%time.Millisecond != 0 {
				return nil, fmt.Errorf("timeout must be an exact number of milliseconds from 1ms to %s", maxText)
			}
			timeoutMs := int(duration / time.Millisecond)
			request := api.ComputerCommandRequest{ComputerSessionId: id, RequestId: requestID}
			var streamExec bool
			var stdin []byte
			switch kind {
			case "exec":
				if len(args) < 2 || cmd.ArgsLenAtDash() != 1 {
					return nil, errors.New("exec requires C1 followed by -- and structured argv")
				}
				streamExec = computerExecStreams(cmd)
				stdinPath, _ := cmd.Flags().GetString("stdin")
				stdinLimit := api.ComputerMaxCommandBytes
				if streamExec {
					stdinLimit = api.ComputerMaxStreamStdinBytes
				}
				if stdinPath != "" {
					stdin, err = readComputerLocalInput(cmd, stdinPath, stdinLimit, duration)
					if err != nil {
						return nil, err
					}
				}
				exec := api.ComputerExec{Argv: args[1:], TimeoutMs: &timeoutMs}
				if !streamExec {
					encoded := api.EncodeComputerBytes(stdin)
					exec.Stdin = &encoded
				}
				if argv := strings.Join(exec.Argv, " "); strings.Contains(argv, "Library/LaunchAgents") && !strings.Contains(argv, computerAccountLaunchAgents) {
					fmt.Fprintf(cmd.ErrOrStderr(), "revyl: exec runs with HOME=/Users/computer/workspace, but macOS loads LaunchAgents at login only from %s\n", computerAccountLaunchAgents)
				}
				if cmd.Flags().Changed("cwd") {
					cwd, _ := cmd.Flags().GetString("cwd")
					exec.Cwd = &cwd
				}
				if cmd.Flags().Changed("env") {
					entries, _ := cmd.Flags().GetStringArray("env")
					env, envErr := computerExecEnv(entries)
					if envErr != nil {
						return nil, envErr
					}
					exec.Env = &env
				}
				invocation.execOptions = exec.Cwd != nil || exec.Env != nil || duration > 5*time.Minute
				if err := api.ValidateComputerExec(exec); err != nil {
					return nil, err
				}
				err = request.Command.FromComputerExec(exec)
			case "file_read", "file_write", "file_stat":
				if len(args) != 2 {
					return nil, errors.New("file operation requires a computer UUID or name and a guest-relative path")
				}
				if err := api.ValidateComputerPath(args[1]); err != nil {
					return nil, err
				}
				invocation.fileKind = kind
				if kind == "file_read" {
					limit, _ := cmd.Flags().GetInt("max-bytes")
					invocation.readMaxBytes = limit
					err = request.Command.FromComputerFileRead(api.ComputerFileRead{Path: args[1], MaxBytes: &limit, TimeoutMs: &timeoutMs})
				}
				if kind == "file_stat" {
					err = request.Command.FromComputerFileStat(api.ComputerFileStat{Path: args[1], TimeoutMs: &timeoutMs})
				}
				if kind == "file_write" {
					path, _ := cmd.Flags().GetString("from")
					if path == "" {
						return nil, errors.New("file write requires --from FILE or --from -")
					}
					data, readErr := readComputerLocalInput(cmd, path, api.ComputerMaxWriteBytes, duration)
					if readErr != nil {
						return nil, readErr
					}
					err = request.Command.FromComputerFileWrite(api.ComputerFileWrite{Path: args[1], Data: api.EncodeComputerBytes(data), TimeoutMs: &timeoutMs})
				}
			case "process_list":
				if len(args) != 1 {
					return nil, errors.New("process list requires exactly one computer UUID or name")
				}
				limit, _ := cmd.Flags().GetInt("max-items")
				err = request.Command.FromComputerProcessList(api.ComputerProcessList{MaxItems: &limit, TimeoutMs: &timeoutMs})
			default:
				if len(args) != 2 {
					return nil, errors.New("process operation requires a computer UUID or name and a handle UUID")
				}
				handleID, parseErr := parseComputerUUID(args[1])
				if parseErr != nil {
					return nil, parseErr
				}
				handle := api.ComputerProcessHandle{ComputerSessionId: id, HandleId: handleID}
				if kind == "process_inspect" {
					err = request.Command.FromComputerProcessInspect(api.ComputerProcessInspect{Handle: handle, TimeoutMs: &timeoutMs})
				} else {
					err = request.Command.FromComputerProcessTerminate(api.ComputerProcessTerminate{Handle: handle, TimeoutMs: &timeoutMs})
				}
			}
			if err != nil {
				return nil, errors.New("computer request could not be encoded")
			}
			if err := api.ValidateComputerCommand(request); err != nil {
				return nil, err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "computer_session_id=%s request_id=%s operation_id=%s\n", id, requestID, invocation.OperationID)
			client, err := computerClient(cmd)
			if err != nil {
				return nil, err
			}
			if streamExec {
				return streamComputerExec(cmd, client, request, stdin, invocation)
			}
			response, err := client.SubmitComputerOperation(cmd.Context(), request)
			if err == nil && kind == "file_read" {
				invocation.readFileSizeBytes = statComputerFilePastRead(cmd, client, *response, id, args[1], timeoutMs, invocation.readMaxBytes)
			}
			return response, err
		})
	}
	return command
}

// computerFileReadJSON is a file read's JSON once a read that filled its
// --max-bytes limit learned the file's size.
type computerFileReadJSON struct {
	api.ComputerCommandResponse
	Truncated bool `json:"truncated"`
	SizeBytes int  `json:"size_bytes"`
}

// statComputerFilePastRead returns the size of the file a read filled up to
// maxBytes, so the output can tell a whole file from one cut short; nil when
// the read was shorter or the size couldn't be read.
func statComputerFilePastRead(cmd *cobra.Command, client *api.Client, read api.ComputerCommandResponse, id uuid.UUID, path string, timeoutMs, maxBytes int) *int {
	info, err := api.InspectComputerExecution(read)
	if err != nil || info.Kind != "file_read" || len(info.Data) != maxBytes {
		return nil
	}
	request := api.ComputerCommandRequest{ComputerSessionId: id, RequestId: uuid.New()}
	if request.Command.FromComputerFileStat(api.ComputerFileStat{Path: path, TimeoutMs: &timeoutMs}) != nil {
		return nil
	}
	response, err := client.SubmitComputerOperation(cmd.Context(), request)
	if err != nil {
		return nil
	}
	stat, err := api.InspectComputerExecution(*response)
	if err != nil {
		return nil
	}
	return stat.SizeBytes
}

// computerExecStreams says whether exec streams its output: --stream or
// --no-stream when given, else when stdout is a terminal without --json.
func computerExecStreams(cmd *cobra.Command) bool {
	if cmd.Flags().Changed("stream") || cmd.Flags().Changed("no-stream") {
		stream, _ := cmd.Flags().GetBool("stream")
		return stream
	}
	jsonOutput, _ := cmd.Flags().GetBool("json")
	stdout, ok := ui.UnwrapWriter(cmd.OutOrStdout()).(*os.File)
	return !jsonOutput && ok && term.IsTerminal(int(stdout.Fd()))
}

// streamComputerExec runs an exec with its output streamed, writing chunks to
// stdout and stderr, or each event line with --json, as they arrive. When the
// backend or computer cannot stream, it runs the exec buffered instead.
func streamComputerExec(cmd *cobra.Command, client *api.Client, request api.ComputerCommandRequest, stdin []byte, invocation *computerInvocation) (any, error) {
	jsonOutput, _ := cmd.Flags().GetBool("json")
	result, err := client.StreamComputerExec(cmd.Context(), request, stdin, func(event api.ComputerExecStreamEvent) error {
		if jsonOutput {
			invocation.streamedJSON = true
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\n", event.Line); err != nil {
				return errors.New("computer output could not be written")
			}
			return nil
		}
		switch event.Stream {
		case "stdout":
			return writeComputerOutput(cmd.OutOrStdout(), event.Data, len(event.Data))
		case "stderr":
			return writeComputerOutput(cmd.ErrOrStderr(), event.Data, len(event.Data))
		}
		return nil
	})
	if err == nil {
		return result, nil
	}
	if !errors.Is(err, api.ErrComputerExecStreamUnsupported) {
		return nil, err
	}
	exec, _ := request.Command.AsComputerExec()
	encoded := api.EncodeComputerBytes(stdin)
	exec.Stdin = &encoded
	if api.ValidateComputerExec(exec) != nil {
		return nil, fmt.Errorf("%w, and without streaming exec takes at most %d bytes of argv, stdin, working directory and environment together; send less stdin, or upload it with revyl computer files write first", api.ErrComputerExecStreamUnsupported, api.ComputerMaxCommandBytes)
	}
	if err := request.Command.FromComputerExec(exec); err != nil {
		return nil, errors.New("computer request could not be encoded")
	}
	if cmd.Flags().Changed("stream") {
		fmt.Fprintln(cmd.ErrOrStderr(), computerExecStreamFallbackNotice)
	}
	return client.SubmitComputerOperation(cmd.Context(), request)
}

var computerUnknownOutcomes = map[string]string{
	"stopped":        "the computer was stopped or deleted, or reached the end of its lifetime, while the command ran, so it may have run only in part",
	"owner_lost":     "Revyl lost the worker running this computer while the command ran, so it may have run only in part",
	"lost_ack":       "the computer stopped answering before it confirmed the command's result, so it may have run only in part",
	"executor_error": "the computer couldn't run the command, or lost track of it, for example with no processes or memory left, so it may have run only in part; if this keeps happening, copy out the files you need with revyl computer download, then stop the computer with revyl computer stop and start it again, or create a new one",
}

// computerRestartedOutcome explains a lost answer whose process certainly
// ended: only a restart of the computer's operating system proves that.
const computerRestartedOutcome = "the computer restarted while the command ran, which ended it, so it may have run only in part"

// computerRefusedOutcome explains an executor error with nothing left running:
// the computer only answers that when it refuses a command before running it.
const computerRefusedOutcome = "the computer refused the command before running it, because it was busy with other commands or had reached its limit of commands, so nothing ran and it's safe to try again; if this keeps happening, copy out the files you need with revyl computer download, then stop the computer with revyl computer stop and start it again, or create a new one"

const computerExecStreamFallbackNotice = "revyl: this computer can't stream exec output yet, so its output prints when the command ends; it also runs one exec at a time, so this one first waits for any exec already running there, such as a revyl computer tunnel"

// computerExecEnv reads --env entries: NAME=VALUE, or NAME to copy that local
// variable, so a secret need not appear on the local command line.
func computerExecEnv(entries []string) (map[string]string, error) {
	env := make(map[string]string, len(entries))
	for _, entry := range entries {
		name, value, hasValue := strings.Cut(entry, "=")
		if !hasValue {
			var ok bool
			if value, ok = os.LookupEnv(name); !ok {
				return nil, fmt.Errorf("--env %s: no local environment variable %s; pass NAME=VALUE or export it first", name, name)
			}
		}
		env[name] = value
	}
	return env, nil
}

// resolveComputerID reads a computer's canonical UUID, or resolves a live
// persistent computer's name to that computer's ID.
func resolveComputerID(cmd *cobra.Command, invocation *computerInvocation, value string) (uuid.UUID, error) {
	if _, err := uuid.Parse(value); err == nil || !api.ValidComputerName(value) {
		return parseComputerUUID(value)
	}
	client, err := computerClient(cmd)
	if err != nil {
		return uuid.Nil, err
	}
	if invocation != nil {
		invocation.addressedByName = true
	}
	return client.ResolvePersistentComputer(cmd.Context(), value)
}

func parseComputerUUID(value string) (uuid.UUID, error) {
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil || value != id.String() {
		return uuid.Nil, errors.New("computer, request and handle IDs must be canonical nonzero UUIDs")
	}
	return id, nil
}

// parseComputerReference reads a persistent computer's canonical UUID or its name.
func parseComputerReference(value string) (api.ComputerReference, error) {
	if _, err := uuid.Parse(value); err == nil {
		id, err := parseComputerUUID(value)
		return api.ComputerReference{ID: id}, err
	}
	if !api.ValidComputerName(value) {
		return api.ComputerReference{}, errors.New("a computer is named by its canonical UUID or its name: " + api.ComputerNameRule)
	}
	return api.ComputerReference{Name: value}, nil
}

// computerLabels reads repeated KEY=VALUE flags; nil when none were given.
func computerLabels(flags []string) (map[string]string, error) {
	if len(flags) == 0 {
		return nil, nil
	}
	if len(flags) > api.ComputerMaxLabels {
		return nil, fmt.Errorf("a computer takes at most %d labels", api.ComputerMaxLabels)
	}
	labels := make(map[string]string, len(flags))
	for _, flag := range flags {
		key, value, ok := strings.Cut(flag, "=")
		if _, seen := labels[key]; !ok || seen || !api.ValidComputerLabelText(key) || !api.ValidComputerLabelText(value) {
			return nil, fmt.Errorf("--label %q must be KEY=VALUE with a key used once, each 1-64 letters, digits, '.', '_' or '-', starting with a letter or digit", flag)
		}
		labels[key] = value
	}
	return labels, nil
}

func computerUUIDOrNew(value string) (uuid.UUID, error) {
	if value == "" {
		return uuid.New(), nil
	}
	return parseComputerUUID(value)
}

func computerLifetimeSeconds(lifetime time.Duration) (int, error) {
	if lifetime < time.Minute || lifetime%time.Second != 0 {
		return 0, errors.New("--timeout must be whole seconds, at least 1m")
	}
	return int(lifetime / time.Second), nil
}

func computerDisplaySize(value string) (*api.ComputerDisplaySize, error) {
	if value == "" {
		return nil, nil
	}
	var width, height int
	if n, err := fmt.Sscanf(value, "%dx%d", &width, &height); err != nil || n != 2 || fmt.Sprintf("%dx%d", width, height) != value ||
		width < 800 || width > 1920 || height < 600 || height > 1080 || width%2 != 0 || height%2 != 0 {
		return nil, errors.New("--display must be WIDTHxHEIGHT with an even width from 800 to 1920 and an even height from 600 to 1080, for example 1440x900")
	}
	return &api.ComputerDisplaySize{Width: width, Height: height}, nil
}

// computerCreateRefused reports whether the server refused a create outright,
// so no computer exists under the requested ID. A start_failed computer was
// recorded, a request_conflict ID belongs to an existing computer, and an
// uncoded or transport failure leaves the outcome unknown.
func computerCreateRefused(err error) bool {
	var refusal *api.APIError
	return errors.As(err, &refusal) && refusal.Code != "" && refusal.Code != "start_failed" && refusal.Code != "request_conflict"
}

func computerDisplayAnalytics(display *api.ComputerDisplaySize) (preset string, sizeBucket string) {
	if display == nil {
		return "default", "1280x800"
	}
	switch size := fmt.Sprintf("%dx%d", display.Width, display.Height); size {
	case "1280x800", "1280x1024", "1920x1080":
		return "custom", size
	}
	return "custom", "other"
}

// computerSessionProfileRequest is what a create sends for a session profile,
// resolved the way device starts resolve theirs: from the checkout, the
// default, --session-profile, else the checkout's session.default_profile, sent
// by name with its definition and script as this checkout has them.
// --from-checkout=false sends --session-profile, else the project's default,
// for Revyl to read from Git. Both send the project in .revyl/config.yaml and
// the commit --commit names, else the Git branch: --branch, else the
// checkout's.
func computerSessionProfileRequest(cmd *cobra.Command, osName string) (sessionprofile.Start, error) {
	pick, _ := cmd.Flags().GetString("session-profile")
	pick = strings.TrimSpace(pick)
	fromCheckout, _ := cmd.Flags().GetBool(fromCheckoutFlagName)
	explicit := pick != "" && pick != config.NoSessionProfile
	gitRefFlagChanged := cmd.Flags().Changed("branch") || cmd.Flags().Changed("commit")
	asked := explicit || cmd.Flags().Changed(fromCheckoutFlagName) || gitRefFlagChanged
	if explicit && !config.ValidSessionProfileName(pick) {
		return sessionprofile.Start{}, fmt.Errorf("--session-profile %q isn't a session profile name: use 1-64 lowercase letters, digits or hyphens, or none", pick)
	}
	if pick == config.NoSessionProfile {
		if cmd.Flags().Changed(fromCheckoutFlagName) || gitRefFlagChanged {
			return sessionprofile.Start{}, errors.New("--from-checkout, --branch and --commit need a session profile, not none")
		}
		return sessionprofile.Start{}, nil
	}
	if osName != "macos" {
		if asked {
			return sessionprofile.Start{}, errors.New("--session-profile, --from-checkout, --branch and --commit run only on --os macos")
		}
		return sessionprofile.Start{}, nil
	}
	project, err := resolveLocalProjectConfiguration()
	if err != nil {
		if asked {
			return sessionprofile.Start{}, actionableLocalConfigError(err)
		}
		return sessionprofile.Start{}, nil
	}
	var session config.AuthoredSession
	if project.Authored.Session != nil {
		session = *project.Authored.Session
	}
	branch, _ := cmd.Flags().GetString("branch")
	var commitSHA string
	if cmd.Flags().Changed("commit") {
		commit, _ := cmd.Flags().GetString("commit")
		commitSHA, err = sessionProfileCommitSHA(cmd.Context(), project.ProjectRoot, commit)
		if err != nil {
			return sessionprofile.Start{}, err
		}
		if commitSHA != strings.ToLower(strings.TrimSpace(commit)) {
			fmt.Fprintf(cmd.ErrOrStderr(), "--commit %s is commit %s\n", strings.TrimSpace(commit), commitSHA)
		}
	}
	profile, err := sessionprofile.ResolveStart(cmd.Context(), sessionprofile.StartOptions{
		Session:       session,
		ProjectRoot:   project.ProjectRoot,
		ConfigPath:    project.ConfigPath,
		Pick:          pick,
		FromCheckout:  fromCheckout,
		GitBranchName: branch,
		CommitSHA:     commitSHA,
		Asked:         asked,
	})
	if err != nil {
		if fromCheckout && !errors.Is(err, sessionprofile.ErrNoProjectID) {
			return sessionprofile.Start{}, fmt.Errorf("%w; rerun with --%s=false to use the profile Revyl has from Git", err, fromCheckoutFlagName)
		}
		return sessionprofile.Start{}, err
	}
	if profile.Instruction == nil && gitRefFlagChanged {
		return sessionprofile.Start{}, errors.New("--branch and --commit need a session profile: pass --session-profile, set session.default_profile, or pass --from-checkout=false")
	}
	return profile, nil
}

// sessionProfileCommitSHA is the full commit --commit names: a full SHA as
// given, else the commit this checkout's Git resolves a short SHA or tag to.
// A full SHA skips the checkout, which may not have fetched it; Revyl checks
// that the repository has it either way.
func sessionProfileCommitSHA(ctx context.Context, projectRoot, commit string) (string, error) {
	commit = strings.TrimSpace(commit)
	if commit == "" || strings.HasPrefix(commit, "-") {
		return "", fmt.Errorf("--commit %q isn't a commit SHA or tag", commit)
	}
	if lower := strings.ToLower(commit); fullGitCommitSHA.MatchString(lower) {
		return lower, nil
	}
	resolved, err := checkoutdefinitions.RunGit(ctx, projectRoot, "rev-parse", "--verify", commit+"^{commit}")
	if err != nil && strings.Contains(err.Error(), "ambiguous") {
		return "", fmt.Errorf("--commit %s matches more than one commit in this checkout; pass more of its SHA", commit)
	}
	if err != nil {
		return "", fmt.Errorf("--commit %s isn't a commit or tag in this checkout's Git; fetch it into the checkout, or pass the full commit SHA", commit)
	}
	return strings.TrimSpace(resolved), nil
}

func computerClient(cmd *cobra.Command) (*api.Client, error) {
	key, err := getAPIKey()
	if err != nil {
		return nil, err
	}
	return api.NewClientWithDevMode(key, commandDevMode(cmd)), nil
}

func runComputerCommand(cmd *cobra.Command, run func(*computerInvocation) (any, error)) error {
	invocation := &computerInvocation{}
	warnOfOperationsLeft := api.HoldComputerOperationsLeftWarning()
	value, err := run(invocation)
	warnOfOperationsLeft()
	completion := analytics.CommandCompletion{Domain: "computer", Properties: map[string]any{}}
	performance, isPerformance := value.(*computerPerformanceResult)
	streamed, isStreamed := value.(*api.ComputerExecStreamResult)
	if isStreamed {
		value = &streamed.Response
	}
	if invocation.ComputerSessionID != "" {
		completion.Properties["entity_id"] = invocation.ComputerSessionID
	}
	if invocation.addressedByName {
		completion.Properties["computer_addressed_by"] = "name"
	}
	if cmd.Name() == "create" && invocation.ComputerSessionID != "" {
		completion.Properties["computer_display_preset"], completion.Properties["computer_display_size"] = computerDisplayAnalytics(invocation.createdDisplay)
		if invocation.sessionProfilePick != "" {
			completion.Properties["session_profile_pick"] = string(invocation.sessionProfilePick)
			completion.Properties["session_profile_script_sent"] = invocation.sessionScriptSent
		}
	}
	if isPerformance && performance.Page != nil {
		completion.DomainStatus = string(performance.Page.State)
	}
	jsonOutput, _ := cmd.Flags().GetBool("json")
	if err != nil {
		var refusal *api.APIError
		if invocation.execOptions && errors.As(err, &refusal) && refusal.Code == "invalid_request" {
			refusal.Hint = "This server may not accept --cwd, --env or an exec --timeout over 5m yet; retry without them, for example -- /bin/zsh -lc 'cd DIR && COMMAND'."
		}
		if !jsonOutput && errors.As(err, &refusal) {
			if message, ok := computerPersistentRefusals[refusal.Code]; ok {
				refusal.Message = message
			}
			if cmd.Name() == "start" && refusal.Code == "run_conflict" {
				refusal.Message = computerStartRunConflict
			}
		}
		if cmd.Name() == "start" && errors.As(err, &refusal) && refusal.Code == "inference_unavailable" {
			refusal.Message = "no computer host with its own vision model is up right now, so this computer created with --inference did not start"
			refusal.Hint = strings.Replace(refusal.Hint, api.InferenceUnavailableCreateHint, "Retry later, or start this run without its model with revyl computer start "+invocation.ComputerSessionID+" --no-inference.", 1)
		}
		if cmd.Name() == "start" && errors.As(err, &refusal) && refusal.Code == "sku_unavailable" {
			refusal.Message = "no host of this computer's SKU is free right now, so it did not start"
			refusal.Hint = "Retry later: a persistent computer keeps the SKU it was created with; revyl computer skus lists the SKUs hosts serve now."
		}
		if errors.As(err, &refusal) && refusal.Code == "operation_limit" && invocation.ComputerSessionID != "" {
			refusal.Hint = strings.ReplaceAll(refusal.Hint, "C1", invocation.ComputerSessionID)
		}
		invocation.Error = err.Error()
		if errors.As(err, &refusal) {
			invocation.ErrorCode = refusal.Code
		}
		if errors.Is(err, api.ErrComputerOutcomeUnconfirmed) {
			invocation.Status = "unconfirmed"
			completion.DomainStatus = "unconfirmed"
		}
		analytics.SetCommandCompletion(cmd.Context(), completion)
		if jsonOutput && !(isPerformance && performance.Watch) && !invocation.streamedJSON {
			if errors.As(err, &refusal) && refusal.BillingURL != "" {
				invocation.BillingURL, invocation.BillingAction = refusal.BillingURL, string(refusal.BillingAction)
				invocation.NextStep = billingRefusalGuidance(cmd.Context(), &api.BillingRefusal{BillingAction: refusal.BillingAction, UpgradeBenefits: refusal.UpgradeBenefits, NoFreeMinutes: refusal.NoFreeMinutes})
				invocation.NoFreeMinutes = refusal.NoFreeMinutes
				refusal.BillingReported = true
			}
			if errors.As(err, &refusal) && refusal.EnterpriseURL != "" {
				invocation.BillingURL, invocation.BillingAction = refusal.EnterpriseURL, string(api.BillingActionContactSales)
				invocation.NextStep = "Agents: tell the person Enterprise gets dedicated local inference capacity at the link. Until then, retry later or work without the host's model."
			}
			if invocation.createRefused {
				invocation.ComputerSessionID = ""
				if refusal.Code == "runtime_unavailable" {
					invocation.NextStep = computerNoCapacityNextStep
				}
			}
			if invocation.NextStep == "" {
				invocation.NextStep = notSignedInNextStep(cmd.Context(), err)
			}
			if outputErr := writeComputerJSON(cmd.OutOrStdout(), invocation, api.ComputerMaxResponseJSON); outputErr != nil {
				return outputErr
			}
			return stdoutJSONErrorWritten{analytics.WithSafeDiagnostic(err, "computer request failed")}
		}
		return analytics.WithSafeDiagnostic(err, "computer request failed")
	}
	exitCode := 0
	exitMessage := "computer command did not confirm a successful recorded outcome; inspect the original run or operation"
	switch result := value.(type) {
	case *api.ComputerScreenshot:
		completion.DomainStatus = "succeeded"
		if err := writeComputerScreenOutput(cmd, result, jsonOutput); err != nil {
			return analytics.WithSafeDiagnostic(err, "computer screen output failed")
		}
	case *api.ComputerScreenActionResult:
		completion.DomainStatus = "succeeded"
		if result.AX != nil && result.AX.Status != "passed" && result.AX.Reason != "pointer" {
			completion.DomainStatus = result.AX.Status
			exitCode, exitMessage = 1, "computer action "+result.AX.Status+": the accessibility tree did not show it, so it may or may not have happened; take a screenshot before acting again"
		}
		if err := writeComputerScreenOutput(cmd, result, jsonOutput); err != nil {
			return analytics.WithSafeDiagnostic(err, "computer screen output failed")
		}
	case *api.ComputerStepResult:
		completion.DomainStatus = result.Status
		if result.Status != "passed" {
			exitCode, exitMessage = 1, fmt.Sprintf("computer %s %s", result.StepType, result.Status)
		}
		if err := writeComputerStep(cmd, result, jsonOutput); err != nil {
			return analytics.WithSafeDiagnostic(err, "computer step output failed")
		}
	case *api.ComputerWaitResult:
		completion.DomainStatus = result.Status
		if result.Status != "passed" {
			exitCode, exitMessage = 1, "computer wait "+result.Status
		}
		if err := writeComputerWait(cmd, result, jsonOutput); err != nil {
			return analytics.WithSafeDiagnostic(err, "computer wait output failed")
		}
	case *api.ComputerScreenAX:
		completion.DomainStatus = "succeeded"
		if err := writeComputerScreenAX(cmd, result, jsonOutput); err != nil {
			return analytics.WithSafeDiagnostic(err, "computer "+api.ComputerScreenAXName+" output failed")
		}
	case *api.ComputerAppOpenResult:
		completion.DomainStatus = result.Status
		if result.Status != "opened" {
			exitCode, exitMessage = 1, "computer open "+result.Status
		}
		if err := writeComputerAppOpen(cmd, result, jsonOutput); err != nil {
			return analytics.WithSafeDiagnostic(err, "computer open output failed")
		}
	case *api.ComputerAppPermissionsResult:
		completion.DomainStatus = result.Status
		completion.Properties["permission_count"] = len(result.Permissions)
		if result.Status != "applied" {
			exitCode, exitMessage = 1, "computer permissions "+result.Status
		}
		if err := writeComputerAppPermissions(cmd, result, jsonOutput); err != nil {
			return analytics.WithSafeDiagnostic(err, "computer permissions output failed")
		}
	case *computerAudioResult:
		completion.DomainStatus = result.State
		switch result.State {
		case "failed":
			exitCode, exitMessage = 1, "computer audio failed: "+result.Reason
			if reason, ok := computerAudioReasons[result.Reason]; ok {
				exitMessage += ": " + reason
			}
		case "stopped":
			exitCode, exitMessage = 1, "computer audio stopped before the whole clip played: a stop or a newer clip cut it short"
		}
		if err := writeComputerAudio(cmd, result, jsonOutput); err != nil {
			return analytics.WithSafeDiagnostic(err, "computer audio output failed")
		}
	case *api.ComputerCommandResponse:
		info, inspectErr := api.InspectComputerExecution(*result)
		if inspectErr != nil {
			return inspectErr
		}
		completion.DomainStatus = info.Outcome
		completion.Properties["computer_outcome"] = info.Outcome
		completion.Properties["computer_evidence_write_status"] = string(result.Evidence)
		analytics.SetCommandCompletion(cmd.Context(), completion)
		switch info.Outcome {
		case "failed":
			exitCode = 1
			exitMessage = "Command failed: " + info.ErrorCode
			if info.ErrorCode == "not_found" && invocation.fileKind == "file_write" {
				exitMessage += ": the parent directory doesn't exist in the computer's workspace; create it first with revyl computer exec ID -- mkdir -p DIR"
			} else if info.ErrorCode == "not_found" && invocation.fileKind != "" {
				exitMessage += ": nothing exists at that path in the computer's workspace"
			} else if info.ErrorCode == "not_found" && cmd.Name() == "exec" {
				exitMessage += ": the program, or the --cwd directory, doesn't exist in the computer"
			}
			if info.ExitCode != nil {
				exitMessage = fmt.Sprintf("Command exited with code %d", *info.ExitCode)
				if *info.ExitCode > 0 && *info.ExitCode <= 255 {
					exitCode = *info.ExitCode
				}
			}
		case "timed_out":
			exitCode = 124
			exitMessage = "Command timed out"
			if info.Queued {
				exitMessage = "Command never started: it wasn't sent to the computer, so nothing ran and it's safe to try again; if the computer is busy with other commands, use a longer --timeout"
			}
		case "unknown":
			exitCode = 125
			exitMessage = "Command outcome unknown: " + info.ErrorCode
			if reason, ok := computerUnknownOutcomes[info.ErrorCode]; ok {
				if info.ErrorCode == "lost_ack" && info.Terminated {
					reason = computerRestartedOutcome
				} else if info.ErrorCode == "executor_error" && info.Terminated {
					reason = computerRefusedOutcome
				}
				exitMessage += ": " + reason
			}
		}
		if exitCode == 0 && result.Evidence != "recorded" {
			exitCode = 74
		}
		if isStreamed {
			if !jsonOutput {
				if streamed.OutputTruncated {
					fmt.Fprintln(cmd.ErrOrStderr(), "revyl: some output was dropped: past 64 MiB, or more than this connection kept up with (write it to a file in the computer and read that)")
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "\noperation_id=%s outcome=%s evidence=%s\n", result.OperationId, info.Outcome, result.Evidence)
			}
		} else if !jsonOutput && (info.Kind == "exec" || info.Kind == "file_read") {
			stdout := info.Stdout
			if info.Kind == "file_read" {
				stdout = info.Data
			}
			if err := writeComputerOutput(cmd.OutOrStdout(), stdout, api.ComputerMaxOutputBytes); err != nil {
				return err
			}
			if err := writeComputerOutput(cmd.ErrOrStderr(), info.Stderr, api.ComputerMaxOutputBytes); err != nil {
				return err
			}
			kept := len(info.Stdout) + len(info.Stderr)
			if info.Kind == "exec" && info.OutputTruncated && kept < api.ComputerMaxOutputBytes {
				fmt.Fprintln(cmd.ErrOrStderr(), "revyl: some output was dropped on its way back (write it to a file in the computer and read that)")
			} else if info.Kind == "exec" && (info.OutputTruncated || info.StdoutByteCount == nil && kept == api.ComputerMaxOutputBytes) {
				written := ""
				if info.StdoutByteCount != nil && info.StderrByteCount != nil {
					written = fmt.Sprintf(" of the %d stdout and %d stderr bytes the command wrote", *info.StdoutByteCount, *info.StderrByteCount)
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "revyl: output reached the %g MiB limit; the rest%s was dropped (pipe through head or redirect to a file)\n", float64(api.ComputerMaxOutputBytes)/(1<<20), written)
			}
			if size := invocation.readFileSizeBytes; size != nil && *size > len(info.Data) {
				fmt.Fprintf(cmd.ErrOrStderr(), "revyl: read only the first %d of the file's %d bytes; revyl computer download copies a whole file\n", len(info.Data), *size)
			} else if size == nil && info.Kind == "file_read" && invocation.readMaxBytes > 0 && len(info.Data) == invocation.readMaxBytes {
				fmt.Fprintf(cmd.ErrOrStderr(), "revyl: the read stopped at the %d-byte --max-bytes limit, so the file may be longer; revyl computer download copies a whole file\n", invocation.readMaxBytes)
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "\noperation_id=%s outcome=%s evidence=%s\n", result.OperationId, info.Outcome, result.Evidence)
		} else if !jsonOutput && info.Kind == "" && info.Outcome != "succeeded" {
			fmt.Fprintf(cmd.ErrOrStderr(), "operation_id=%s outcome=%s evidence=%s\n", result.OperationId, info.Outcome, result.Evidence)
		} else if size := invocation.readFileSizeBytes; size != nil {
			if err := writeComputerJSON(cmd.OutOrStdout(), computerFileReadJSON{ComputerCommandResponse: *result, Truncated: *size > len(info.Data), SizeBytes: *size}, api.ComputerMaxResponseJSON); err != nil {
				return err
			}
		} else if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
			return err
		}
		if kills := info.OutOfMemoryKillCount; kills != nil && !jsonOutput {
			fmt.Fprintf(cmd.ErrOrStderr(), "revyl: memory ran out while this command ran, so the computer's kernel ended %d of your programs (an Android phone in use counts as one); run fewer jobs at once, then try again\n", *kills)
		}
	case *api.ComputerReportDetail:
		status := api.InspectComputerReport(api.ComputerReport{
			State:               (*api.ComputerReportState)(result.State),
			Release:             (*api.ComputerReportRelease)(result.Release),
			EvidenceWriteStatus: (*api.ComputerReportEvidenceWriteStatus)(result.EvidenceWriteStatus),
		})
		completion.DomainStatus = status.State
		completion.Properties["computer_evidence_write_status"] = status.Evidence
		completion.Properties["computer_release"] = status.Release
		analytics.SetCommandCompletion(cmd.Context(), completion)
		if jsonOutput {
			if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
				return err
			}
		} else {
			full, _ := cmd.Flags().GetBool("full")
			if err := writeComputerDetail(cmd.OutOrStdout(), result, status, full); err != nil {
				return err
			}
			if result.DiskSpace != nil && result.DiskSpace.LowDisk {
				fmt.Fprintf(cmd.ErrOrStderr(), "revyl: warning: guest disk space is low (%s free of %s); builds, installs, or disk saves may fail until space is freed\n", formatComputerDiskGiB(result.DiskSpace.FreeBytes), formatComputerDiskGiB(result.DiskSpace.TotalBytes))
			}
			if status.State == "active" && result.RestartingSince == nil && !api.ComputerSessionProfileUnsettled(result.SessionProfile) {
				printComputerNextSteps(cmd, result.ComputerSessionId.String(), true)
			} else if status.State == "starting" || status.State == "active" {
				printComputerNotReadyStep(cmd, result.ComputerSessionId.String())
			}
		}
	case *api.ComputerRunListResponse:
		completion.DomainStatus = "inspected"
		analytics.SetCommandCompletion(cmd.Context(), completion)
		if jsonOutput {
			if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
				return err
			}
		} else {
			write := writeComputerList
			if cmd.Name() == "computer" {
				write = writeComputerOverview
			}
			if err := write(cmd.OutOrStdout(), result); err != nil {
				return err
			}
			printComputerListNextSteps(cmd, result)
		}
	case *api.ComputerReport:
		status := api.InspectComputerReport(*result)
		completion.DomainStatus = status.State
		completion.Properties["computer_evidence_write_status"] = status.Evidence
		completion.Properties["computer_release"] = status.Release
		analytics.SetCommandCompletion(cmd.Context(), completion)
		if cmd.Name() == "stop" {
			switch {
			case status.Release == "pending" || api.ComputerReleaseSettling(*result):
				exitCode = 75
				exitMessage = "the computer is stopped, but its Mac hasn't confirmed the cleanup yet; run revyl computer stop " + result.ComputerSessionId.String() + " again to confirm it"
			case status.Release == "unknown" || status.State == "owner_lost":
				exitCode = 125
			}
			if exitCode == 0 && status.Evidence != "recorded" {
				exitCode = 74
			}
		}
		if cmd.Name() == "create" {
			profile := result.SessionProfile
			if profile != nil {
				completion.Properties["computer_session_profile_status"] = string(profile.Status)
			}
			switch {
			case invocation.sessionProfile != "" && profile == nil:
				exitCode, exitMessage = 1, fmt.Sprintf("Revyl didn't report session profile %s on this computer, so it may not have run; stop it with revyl computer stop %s", invocation.sessionProfile, result.ComputerSessionId)
			case profile != nil && profile.Status == api.ComputerSessionProfileStatusFailed:
				exitCode, exitMessage = 1, fmt.Sprintf("session profile %s failed, so Revyl stopped the computer", profile.Name)
				if profile.FailureReason != nil {
					exitMessage = fmt.Sprintf("session profile %s failed: %s; Revyl stopped the computer", profile.Name, strings.TrimSuffix(*profile.FailureReason, "."))
				}
			case status.State == "failed" || status.State == "owner_lost":
				exitCode, exitMessage = 125, fmt.Sprintf("computer is %s (release %s), not active", status.State, status.Release)
				if result.FailureReason != nil {
					exitMessage += ". " + computerFailureText(*result.FailureReason, result.Inference != nil)
					if *result.FailureReason == "no_host" && invocation.sku != "" && result.Inference == nil {
						exitMessage = fmt.Sprintf("no host of SKU %s freed up in time, so computer %s did not start. Retry later, or pick another SKU from revyl computer skus", invocation.sku, result.ComputerSessionId)
					}
				}
			case invocation.waited && status.State == "starting":
				exitCode, exitMessage = 124, "computer is still starting at --wait-timeout; check it with revyl computer get, or stop it"
			case invocation.waited && status.State != "active":
				exitCode, exitMessage = 1, fmt.Sprintf("computer is %s (release %s), not active", status.State, status.Release)
			case invocation.waited && profile != nil && profile.Status != api.ComputerSessionProfileStatusSucceeded:
				exitCode = 124
				var stopped *api.ComputerReport
				client, stopErr := computerClient(cmd)
				if stopErr == nil {
					stopped, _, stopErr = client.StopComputerRun(cmd.Context(), result.ComputerSessionId)
				}
				switch {
				case stopErr != nil:
					exitMessage = fmt.Sprintf("session profile %s is still %s at --wait-timeout, and stopping the computer failed (%v), so it keeps running; stop it with revyl computer stop %s", profile.Name, profile.Status, stopErr, result.ComputerSessionId)
				case api.InspectComputerReport(*stopped).Release == "confirmed":
					exitMessage = fmt.Sprintf("session profile %s is still %s at --wait-timeout, so the computer was stopped", profile.Name, profile.Status)
				default:
					exitMessage = fmt.Sprintf("session profile %s is still %s at --wait-timeout, so Revyl was asked to stop computer %s, and its release is %s; confirm it with revyl computer stop %s", profile.Name, profile.Status, result.ComputerSessionId, api.InspectComputerReport(*stopped).Release, result.ComputerSessionId)
				}
			// Pending evidence is a step's record still being written, such as the profile's own cleanup; see revyl-cli/docs/computer-runs.md, Exit codes.
			case status.Evidence == "failed":
				exitCode, exitMessage = 74, fmt.Sprintf("computer %s is %s, but Revyl couldn't record all of its evidence; revyl computer get %s shows what was recorded", result.ComputerSessionId, status.State, result.ComputerSessionId)
			}
		}
		if jsonOutput || cmd.Name() == "report" {
			if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
				return err
			}
		} else {
			line := fmt.Sprintf("computer_session_id=%s report_id=%s state=%s release=%s evidence=%s", result.ComputerSessionId, result.ReportId, status.State, status.Release, status.Evidence)
			if result.SessionProfile != nil {
				line += " session_profile=" + string(result.SessionProfile.Status)
			}
			fmt.Fprintln(cmd.OutOrStdout(), line)
			if cmd.Name() == "create" && exitCode == 0 && status.State == "starting" {
				printComputerNotReadyStep(cmd, result.ComputerSessionId.String())
			}
			if cmd.Name() == "create" && exitCode == 0 && status.State == "active" {
				printComputerNextSteps(cmd, result.ComputerSessionId.String(), true)
			}
		}
	case *api.PersistentComputerStatus:
		completion.DomainStatus = string(result.State)
		if invocation.waited {
			switch {
			case cmd.Name() == "stop" && result.State == api.PersistentComputerStatusStateStopping:
				exitCode, exitMessage = 124, "computer is still stopping at --wait-timeout: its save isn't confirmed, and its disk stays on its Mac for recovery. Check it with revyl computer get; contact support@revyl.ai if it stays stopping"
			case cmd.Name() == "stop" && result.State == api.PersistentComputerStatusStateStarting:
				exitCode, exitMessage = 124, "computer is still ending its start at --wait-timeout; check it with revyl computer get until it is stopped"
			case cmd.Name() == "start" && result.State == api.PersistentComputerStatusStateStarting:
				exitCode, exitMessage = 124, "computer is still starting at --wait-timeout; check it with revyl computer get, or stop it"
			case cmd.Name() == "start" && result.State == api.PersistentComputerStatusStateStopped:
				exitCode, exitMessage = 1, "computer ended before it became active, so it is stopped again with its saved disk unchanged; start it again later"+invocation.startFailure
			case cmd.Name() == "stop" && result.State != api.PersistentComputerStatusStateStopped, cmd.Name() == "start" && result.State != api.PersistentComputerStatusStateRunning:
				exitCode, exitMessage = 1, fmt.Sprintf("computer is %s", result.State)
			}
		}
		if jsonOutput {
			if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
				return err
			}
		} else if err := writePersistentComputerStatus(cmd.OutOrStdout(), result); err != nil {
			return err
		}
		if cmd.Name() == "start" && result.AlreadyRunning != nil && *result.AlreadyRunning {
			if !jsonOutput {
				fmt.Fprintf(cmd.ErrOrStderr(), "revyl: computer %s was already %s (run_session_id=%s); no new run was started and another caller or agent may be using it\n", result.ComputerId, result.State, result.RunSessionId)
			}
		}
	case *api.PersistentComputerListResponse:
		completion.DomainStatus = "inspected"
		analytics.SetCommandCompletion(cmd.Context(), completion)
		if jsonOutput {
			if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
				return err
			}
		} else if err := writePersistentComputerList(cmd.OutOrStdout(), result); err != nil {
			return err
		}
	case *computerCurrentResult:
		completion.DomainStatus = string(result.State)
		if jsonOutput {
			if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
				return err
			}
		} else if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Computer: %s\nState: %s\nExpires: %s\nSession page: %s\n", result.ComputerSessionId, result.State, result.ExpiresAt.Format(time.RFC3339), result.ViewerURL); err != nil {
			return err
		}
	case *computerDeleteResult:
		completion.DomainStatus = result.State
		if jsonOutput {
			if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
				return err
			}
		} else if result.Name != "" {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "name=%s state=%s\n", result.Name, result.State); err != nil {
				return err
			}
		} else if _, err := fmt.Fprintf(cmd.OutOrStdout(), "computer_id=%s state=%s\n", result.ComputerID, result.State); err != nil {
			return err
		}
	case *api.ComputerSnapshot:
		completion.DomainStatus = "inspected"
		if cmd.Name() == "save" {
			completion.DomainStatus = "saved"
		}
		if jsonOutput {
			if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
				return err
			}
		} else if err := writeComputerSnapshot(cmd.OutOrStdout(), result); err != nil {
			return err
		}
	case *api.ComputerSkuListResponse:
		completion.DomainStatus = "inspected"
		if jsonOutput {
			if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
				return err
			}
		} else if err := writeComputerSkus(cmd.OutOrStdout(), result); err != nil {
			return err
		}
	case *api.ComputerSnapshotListResponse:
		completion.DomainStatus = "inspected"
		if jsonOutput {
			if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
				return err
			}
		} else if err := writeComputerSnapshotList(cmd.OutOrStdout(), result); err != nil {
			return err
		}
	case *computerSnapshotDeleteResult:
		completion.DomainStatus = result.State
		if jsonOutput {
			if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
				return err
			}
		} else if _, err := fmt.Fprintf(cmd.OutOrStdout(), "snapshot=%s state=%s\n", result.Snapshot, result.State); err != nil {
			return err
		}
	case *api.ComputerHostingCapability:
		completion.DomainStatus = "inspected"
		analytics.SetCommandCompletion(cmd.Context(), completion)
		if jsonOutput {
			if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
				return err
			}
		} else if err := writeComputerHosting(cmd.OutOrStdout(), result); err != nil {
			return err
		}
	case *api.ComputerInferenceEndpoint:
		env, _ := cmd.Flags().GetBool("env")
		completion.DomainStatus = "available"
		if !result.Available {
			reason := string(*result.Reason)
			completion.DomainStatus = reason
			exitCode, exitMessage = 1, "computer inference endpoint unavailable ("+reason+")"
			if message, ok := computerInferenceUnavailable[reason]; ok {
				exitMessage = message
			}
		}
		if jsonOutput {
			if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
				return err
			}
		} else if result.Available {
			if err := writeComputerInference(cmd.OutOrStdout(), result, env); err != nil {
				return err
			}
		}
	case *api.ComputerRelatedSessionListResponse:
		completion.DomainStatus = "inspected"
		analytics.SetCommandCompletion(cmd.Context(), completion)
		if jsonOutput {
			if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
				return err
			}
		} else if err := writeComputerSessions(cmd.OutOrStdout(), result); err != nil {
			return err
		}
	case *api.ComputerATIFTrajectory:
		completion.DomainStatus = "inspected"
		completion.Properties["computer_evidence_write_status"] = string(result.Extra.Revyl.EvidenceWriteStatus)
		completion.Properties["computer_release"] = string(result.Extra.Revyl.Release)
		analytics.SetCommandCompletion(cmd.Context(), completion)
		if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
			return err
		}
	case *computerPerformanceResult:
		analytics.SetCommandCompletion(cmd.Context(), completion)
		if !result.Watch {
			if jsonOutput {
				return writeComputerJSON(cmd.OutOrStdout(), result.Page, api.ComputerMaxResponseJSON)
			}
			return writeComputerPerformance(cmd.OutOrStdout(), result.Page)
		}
		if result.EndReason == "timeout" {
			completion.ExitCode = 124
			return &commandExitError{code: 124, err: analytics.CompletedWithExitCode(errors.New("performance watch timed out"), completion)}
		}
		if result.EndReason == "cancelled" {
			completion.ExitCode = 130
			return &commandExitError{code: 130, err: analytics.CompletedWithExitCode(errors.New("performance watch canceled"), completion)}
		}
	case *computerExportResult:
		completion.DomainStatus = "exported"
		analytics.SetCommandCompletion(cmd.Context(), completion)
		if jsonOutput {
			if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
				return err
			}
		} else if err := writeComputerExport(cmd.ErrOrStderr(), result); err != nil {
			return err
		}
	case *computerTransferResult:
		completion.DomainStatus = result.State
		analytics.SetCommandCompletion(cmd.Context(), completion)
		switch {
		case result.State == string(api.ComputerFileTransferStatePending):
			exitCode, exitMessage = 124, fmt.Sprintf("computer %s %s is still running inside the computer after 10 minutes", result.Direction, result.TransferID)
			if result.Direction == "upload" {
				exitMessage += fmt.Sprintf("; check the file with revyl computer files stat %s %s before retrying, since a retry starts a new transfer", result.ComputerSessionID, computerPrintable(result.RemotePath))
			} else {
				exitMessage += "; retry the download once it has had time to finish"
			}
		case result.State != string(api.ComputerFileTransferStateSucceeded):
			exitCode, exitMessage = 1, "computer "+result.Direction+" failed: "+result.ErrorCode
			if reason, ok := computerTransferErrors[result.ErrorCode]; ok {
				exitMessage += ": " + reason
			}
			switch result.ErrorCode {
			case "timed_out":
				exitCode = 124
			case "unknown":
				exitCode = 125
			}
		}
		if jsonOutput {
			if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
				return err
			}
		} else if result.State == string(api.ComputerFileTransferStateSucceeded) {
			from, to := result.LocalPath, result.RemotePath
			if result.Direction == "download" {
				from, to = to, from
			}
			size := 0
			if result.SizeBytes != nil {
				size = *result.SizeBytes
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "%sed %s to %s (%d bytes)\n", map[string]string{"upload": "Upload", "download": "Download"}[result.Direction], computerPrintable(from), computerPrintable(to), size)
		}
	case *computerInvocation:
		completion.DomainStatus = "pending"
		exitCode = 75
		if err := writeComputerJSON(cmd.OutOrStdout(), result, api.ComputerMaxResponseJSON); err != nil {
			return err
		}
	default:
		return errors.New("computer command returned an invalid result")
	}
	completion.ExitCode = exitCode
	analytics.SetCommandCompletion(cmd.Context(), completion)
	if exitCode != 0 {
		exitErr := errors.New(exitMessage)
		if invocation.sessionProfilePick != "" {
			exitErr = analytics.WithSafeDiagnostic(exitErr, "computer with a session profile did not become ready")
		}
		return &commandExitError{code: exitCode, err: analytics.CompletedWithExitCode(exitErr, completion)}
	}
	return nil
}
