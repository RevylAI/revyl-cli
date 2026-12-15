package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
)

const (
	agentRunExitStopped      = 2
	agentRunExitFailed       = 3
	agentRunExitWaitTimedOut = 124
	agentRunExitInterrupted  = 130

	// Inside an agent sandbox a shell command is cut off at 2 hours, so a wait
	// there ends first and the agent re-attaches.
	agentRunSandboxWaitTimeout = 110 * time.Minute
	agentRunPollInterval       = 5 * time.Second
	agentRunReadFailureWindow  = 5 * time.Minute

	agentRunIDEnvironmentVariable = "REVYL_AGENT_RUN_ID"
)

// The kinds 'wait --children' waits for besides child runs: work the calling
// run started that ends on its own. Device and computer sessions stay up while
// the run is going, so a wait on them would never return.
var agentRunChildResourceTypes = []string{
	string(api.AgentResourceTypeTestExecution),
	string(api.AgentResourceTypeWorkflowExecution),
	string(api.AgentResourceTypeExplorationRun),
	string(api.AgentResourceTypeBuildJob),
}

// agentRunsWaitOutput is the --json output of 'revyl agent wait'.
type agentRunsWaitOutput struct {
	WaitTimedOut   bool                   `json:"wait_timed_out"`
	AgentRuns      []api.AgentRunObject   `json:"agent_runs"`
	AgentResources []api.AgentResourceRow `json:"agent_resources"`
}

func (output agentRunsWaitOutput) finished() bool {
	for _, run := range output.AgentRuns {
		if run.FinishedAt == nil {
			return false
		}
	}
	for _, row := range output.AgentResources {
		if row.IsResourceActive {
			return false
		}
	}
	return true
}

type agentRunsWaitEnd string

const (
	agentRunsWaitFinished    agentRunsWaitEnd = "finished"
	agentRunsWaitTimedOut    agentRunsWaitEnd = "wait_timed_out"
	agentRunsWaitInterrupted agentRunsWaitEnd = "interrupted"
	agentRunsWaitReadFailed  agentRunsWaitEnd = "read_failed"
)

type agentRunsReader func(ctx context.Context, last agentRunsWaitOutput) (agentRunsWaitOutput, error)

type agentRunsWaitOptions struct {
	deadline  time.Time
	reattach  string
	readFirst bool
	progress  io.Writer
}

func newAgentWaitCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "wait (<agent-run-id>... | --children)",
		Short: "Wait for agent runs to end",
		Long: `Wait until every listed agent run has ended, or with --children until
everything the calling agent run started has ended. It only reads statuses and
holds nothing on the server, so running it again re-attaches.

--children works only inside an agent run, where REVYL_AGENT_RUN_ID is set. It
waits for everything the calling run started directly that ends on its own:
its subagents, test executions, workflow executions, explorations and build
jobs. Device and computer sessions are left out, because they stay up while the
run is going.

Without --json, stdout has one line per item: agent_run or the resource type,
its ID and its status. Progress goes to stderr.

Exit codes, from the agent runs waited for (the highest wins):
  0    every run completed
  1    the command failed, for example a run that isn't visible to you
  2    a run was stopped
  3    a run failed
  124  --wait-timeout passed first; nothing was stopped
  130  interrupted; nothing was stopped`,
		Example: `  revyl agent wait <agent-run-id>
  revyl agent wait <agent-run-id> <agent-run-id> --json
  revyl agent wait <agent-run-id> --wait-timeout 0s
  revyl agent wait --children --json`,
		RunE: agentRunsRunE(runAgentWait),
	}
	command.Flags().Bool("children", false, "Wait for everything the calling agent run started that ends on its own: its subagents, test executions, workflow executions, explorations and build jobs")
	command.Flags().Duration("wait-timeout", 0, "Stop waiting after this long and exit 124, cutting off a read still going; the first read and the one when it runs out get up to 30s, so 0s checks once (default: until everything ends, or 110m inside an agent sandbox)")
	return command
}

func runAgentWait(cmd *cobra.Command, args []string) error {
	children, _ := cmd.Flags().GetBool("children")
	if children == (len(args) > 0) {
		return usageErrorf("pass the agent run IDs to wait for, or --children inside an agent run, but not both")
	}
	waitLimit, err := readAgentRunWaitLimit(cmd)
	if err != nil {
		return err
	}
	deadline := waitLimit.deadlineFromNow()
	client, err := agentRunsClient(cmd)
	if err != nil {
		return err
	}

	var read agentRunsReader
	reattach := "revyl agent wait --children"
	if children {
		callingRunID, err := agentRunCallingRunID()
		if err != nil {
			return err
		}
		read = readAgentRunChildren(client, callingRunID)
	} else {
		agentRunIDs := make([]string, 0, len(args))
		for _, arg := range args {
			agentRunID, err := parseAgentRunsID(arg, "agent run ID")
			if err != nil {
				return err
			}
			if !slices.Contains(agentRunIDs, agentRunID) {
				agentRunIDs = append(agentRunIDs, agentRunID)
			}
		}
		read = readAgentRunsByID(client, agentRunIDs)
		reattach = "revyl agent wait " + strings.Join(agentRunIDs, " ")
	}

	ctx, stopSignals := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	output, end, readErr := waitForAgentRuns(ctx, agentRunsWaitOutput{AgentRuns: []api.AgentRunObject{}, AgentResources: []api.AgentResourceRow{}}, read, agentRunsWaitOptions{
		deadline:  deadline,
		reattach:  reattach,
		readFirst: true,
		progress:  agentRunsProgressWriter(cmd),
	})
	return finishAgentRunsWait(cmd, output, end, readErr, reattach, "", func() error {
		if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
			return writeIndentedJSON(cmd.OutOrStdout(), output)
		}
		stdout := cmd.OutOrStdout()
		for _, run := range output.AgentRuns {
			fmt.Fprintf(stdout, "agent_run %s %s\n", run.AgentRunId, run.AgentRunStatus)
			printAgentRunRepository(stdout, &run)
		}
		for _, row := range output.AgentResources {
			status := stringValue(row.ResourceStatus)
			if status == "" {
				status = "-"
			}
			fmt.Fprintf(stdout, "%s %s %s\n", row.ResourceType, row.ResourceId, status)
		}
		return nil
	})
}

// agentRunWaitLimit is --wait-timeout, read and checked; limited is false
// when the wait lasts until everything ends.
type agentRunWaitLimit struct {
	timeout time.Duration
	limited bool
}

// readAgentRunWaitLimit reads --wait-timeout, so a bad value fails before
// anything is sent.
func readAgentRunWaitLimit(cmd *cobra.Command) (agentRunWaitLimit, error) {
	timeout, _ := cmd.Flags().GetDuration("wait-timeout")
	switch {
	case cmd.Flags().Changed("wait-timeout") && timeout < 0:
		return agentRunWaitLimit{}, usageErrorf("--wait-timeout can't be negative; 0s checks once and returns")
	case cmd.Flags().Changed("wait-timeout"):
		return agentRunWaitLimit{timeout: timeout, limited: true}, nil
	case os.Getenv(agentRunIDEnvironmentVariable) != "":
		return agentRunWaitLimit{timeout: agentRunSandboxWaitTimeout, limited: true}, nil
	default:
		return agentRunWaitLimit{}, nil
	}
}

// deadlineFromNow starts the wait's clock; the zero time waits until
// everything ends.
func (limit agentRunWaitLimit) deadlineFromNow() time.Time {
	return limit.deadlineFrom(time.Now())
}

// deadlineFrom is the wait's deadline on a clock that started at start.
func (limit agentRunWaitLimit) deadlineFrom(start time.Time) time.Time {
	if !limit.limited {
		return time.Time{}
	}
	return start.Add(limit.timeout)
}

func agentRunCallingRunID() (string, error) {
	value := strings.TrimSpace(os.Getenv(agentRunIDEnvironmentVariable))
	if value == "" {
		return "", &agentRunsCommandError{
			message:  "--children works only inside an agent run, where " + agentRunIDEnvironmentVariable + " is set",
			code:     "not_called_from_agent_run",
			nextStep: "Pass the IDs of the agent runs to wait for instead",
			cause:    usageErrorf("not called from an agent run"),
		}
	}
	callingRunID, err := uuid.Parse(value)
	if err != nil {
		return "", usageErrorf("%s is not an agent run ID (a UUID)", agentRunIDEnvironmentVariable)
	}
	return callingRunID.String(), nil
}

func readAgentRunsByID(client *api.Client, agentRunIDs []string) agentRunsReader {
	return func(ctx context.Context, last agentRunsWaitOutput) (agentRunsWaitOutput, error) {
		known := make(map[string]api.AgentRunObject, len(last.AgentRuns))
		for _, run := range last.AgentRuns {
			known[run.AgentRunId.String()] = run
		}
		next := agentRunsWaitOutput{AgentRuns: make([]api.AgentRunObject, 0, len(agentRunIDs)), AgentResources: []api.AgentResourceRow{}}
		for _, agentRunID := range agentRunIDs {
			run, ok := known[agentRunID]
			if !ok || run.FinishedAt == nil {
				read, err := client.GetAgentRun(ctx, agentRunID)
				if err != nil {
					return last, agentRunsRequestError("read agent run "+agentRunID, err)
				}
				run = *read
			}
			next.AgentRuns = append(next.AgentRuns, run)
		}
		return next, nil
	}
}

// readAgentRunChildren reads the calling run's child runs and the tests,
// workflows, explorations and builds it started. A resource row's parent is
// structural, such as a test execution's device session, so it never filters.
func readAgentRunChildren(client *api.Client, callingRunID string) agentRunsReader {
	return func(ctx context.Context, last agentRunsWaitOutput) (agentRunsWaitOutput, error) {
		next := agentRunsWaitOutput{AgentRuns: []api.AgentRunObject{}, AgentResources: []api.AgentResourceRow{}}
		runQuery := url.Values{"parent_agent_run_id": {callingRunID}, "limit": {"100"}}
		for {
			page, err := client.ListAgentRuns(ctx, runQuery)
			if err != nil {
				return last, agentRunsRequestError("list subagents", err)
			}
			next.AgentRuns = append(next.AgentRuns, page.AgentRuns...)
			if page.NextCursor == nil {
				break
			}
			runQuery.Set("cursor", *page.NextCursor)
		}
		resourceQuery := url.Values{"agent_run_id": {callingRunID}, "only_this_run": {"true"}, "resource_type": agentRunChildResourceTypes, "limit": {"100"}}
		for {
			page, err := client.ListAgentResources(ctx, resourceQuery)
			if err != nil {
				return last, agentRunsRequestError("list agent resources", err)
			}
			next.AgentResources = append(next.AgentResources, page.AgentResources...)
			if page.NextCursor == nil {
				break
			}
			resourceQuery.Set("cursor", *page.NextCursor)
		}
		return next, nil
	}
}

// waitForAgentRuns reads every agentRunPollInterval until every run has
// finished and every resource is inactive, the deadline passes, or ctx ends
// on an interrupt. A read still going at the deadline is cut off, so the
// deadline bounds the whole wait, except that a wait that starts by reading,
// and the read when a pause reaches the deadline, get at least the client's
// request timeout: --wait-timeout 0s still checks once, and a run that ended
// before the deadline is seen to have ended. Reads that may recover are
// retried for agentRunReadFailureWindow; it never stops anything.
func waitForAgentRuns(ctx context.Context, output agentRunsWaitOutput, read agentRunsReader, options agentRunsWaitOptions) (agentRunsWaitOutput, agentRunsWaitEnd, error) {
	printed := map[string]string{}
	var readsFailingSince time.Time
	readNow := options.readFirst
	floorNextRead := options.readFirst
	haveRead := !options.readFirst
	for {
		if readNow {
			readDeadline := options.deadline
			if floor := time.Now().Add(api.DefaultTimeout); floorNextRead && !readDeadline.IsZero() && floor.After(readDeadline) {
				readDeadline = floor
			}
			readCtx, cancelRead := ctx, func() {}
			if !readDeadline.IsZero() {
				readCtx, cancelRead = context.WithDeadline(ctx, readDeadline)
			}
			next, err := read(readCtx, output)
			cutOff := errors.Is(readCtx.Err(), context.DeadlineExceeded)
			cancelRead()
			switch {
			case err == nil:
				output = next
				haveRead = true
				readsFailingSince = time.Time{}
			case ctx.Err() != nil:
				return output, agentRunsWaitInterrupted, nil
			case cutOff:
				output.WaitTimedOut = true
				return output, agentRunsWaitTimedOut, nil
			case !agentRunReadMayRecover(err):
				return output, agentRunsWaitReadFailed, err
			case readsFailingSince.IsZero():
				readsFailingSince = time.Now()
				fmt.Fprintf(options.progress, "Could not read the agent runs (%v); retrying for up to %s.\n", err, agentRunReadFailureWindow)
			case time.Since(readsFailingSince) >= agentRunReadFailureWindow:
				return output, agentRunsWaitReadFailed, &agentRunsCommandError{
					message:  fmt.Sprintf("could not read the agent runs for %s: %s; nothing was stopped", agentRunReadFailureWindow, strings.TrimSuffix(err.Error(), ".")),
					cause:    err,
					nextStep: "Re-attach with: " + options.reattach,
				}
			}
		}
		readNow = true
		printAgentRunsProgress(options.progress, output, printed)
		if haveRead && output.finished() {
			return output, agentRunsWaitFinished, nil
		}

		pause := agentRunPollInterval
		if !options.deadline.IsZero() {
			remaining := time.Until(options.deadline)
			if remaining <= 0 {
				output.WaitTimedOut = true
				return output, agentRunsWaitTimedOut, nil
			}
			pause = min(pause, remaining)
		}
		select {
		case <-ctx.Done():
			return output, agentRunsWaitInterrupted, nil
		case <-time.After(pause):
		}
		floorNextRead = !options.deadline.IsZero() && !time.Now().Before(options.deadline)
	}
}

// agentRunReadMayRecover reports whether a failed read is worth repeating:
// transport errors, 5xx and 429. Any other answer won't change by waiting.
func agentRunReadMayRecover(err error) bool {
	var apiErr *api.APIError
	if !errors.As(err, &apiErr) {
		return true
	}
	return apiErr.StatusCode >= http.StatusInternalServerError || apiErr.StatusCode == http.StatusTooManyRequests
}

func printAgentRunsProgress(w io.Writer, output agentRunsWaitOutput, printed map[string]string) {
	for _, run := range output.AgentRuns {
		key, status := run.AgentRunId.String(), string(run.AgentRunStatus)
		if printed[key] != status {
			fmt.Fprintf(w, "Agent run %s: %s\n", key, status)
			printed[key] = status
		}
	}
	for _, row := range output.AgentResources {
		key, status := row.ResourceId.String(), stringValue(row.ResourceStatus)
		if status == "" && row.IsResourceActive {
			status = "active"
		} else if status == "" {
			status = "inactive"
		}
		if printed[key] != status {
			fmt.Fprintf(w, "%s %s: %s\n", row.ResourceType, key, status)
			printed[key] = status
		}
	}
}

// finishAgentRunsWait writes the result and returns the error that sets the
// exit code. entityID is a run ID the server issued in this command, which
// analytics may record; an ID the caller typed never is.
func finishAgentRunsWait(cmd *cobra.Command, output agentRunsWaitOutput, end agentRunsWaitEnd, readErr error, reattach, entityID string, writeResult func() error) error {
	completion := analytics.CommandCompletion{Domain: agentRunAnalyticsDomain}
	if entityID != "" {
		completion.Properties = map[string]interface{}{"entity_id": entityID}
	}
	if end == agentRunsWaitReadFailed {
		completion.DomainStatus = string(end)
		analytics.SetCommandCompletion(cmd.Context(), completion)
		return readErr
	}
	if err := writeResult(); err != nil {
		return err
	}

	exitCode := 0
	var err error
	completion.DomainStatus = string(end)
	switch end {
	case agentRunsWaitTimedOut:
		exitCode = agentRunExitWaitTimedOut
		err = fmt.Errorf("--wait-timeout passed with agent runs still going; nothing was stopped. Re-attach with: %s", reattach)
	case agentRunsWaitInterrupted:
		exitCode = agentRunExitInterrupted
		err = fmt.Errorf("interrupted with agent runs still going; nothing was stopped. Re-attach with: %s", reattach)
	default:
		var ended []string
		for _, run := range output.AgentRuns {
			code, summary := agentRunOutcome(run)
			if code != 0 {
				ended = append(ended, summary)
			}
			exitCode = max(exitCode, code)
		}
		err = errors.New(strings.Join(ended, "\n"))
		switch exitCode {
		case 0:
			completion.DomainStatus = "completed"
		case agentRunExitStopped:
			completion.DomainStatus = "stopped"
		case agentRunExitFailed:
			completion.DomainStatus = "failed"
		default:
			completion.DomainStatus = "unknown_status"
		}
	}
	if exitCode == 0 {
		analytics.SetCommandCompletion(cmd.Context(), completion)
		return nil
	}
	completion.ExitCode = exitCode
	diagnostic := "agent runs wait ended: " + completion.DomainStatus
	return &commandExitError{code: exitCode, err: analytics.CompletedWithExitCode(&agentRunsOutputWrittenError{err: analytics.WithSafeDiagnostic(err, diagnostic)}, completion)}
}

// agentRunOutcome gives a finished run's exit code and, when it didn't
// complete, the line that says how it ended.
func agentRunOutcome(run api.AgentRunObject) (int, string) {
	see := ""
	if runURL := stringValue(run.AgentRunUrl); runURL != "" {
		see = "; see " + runURL
	}
	switch run.AgentRunStatus {
	case api.AgentRunAgentRunStatusCompleted:
		return 0, ""
	case api.AgentRunAgentRunStatusStopped:
		return agentRunExitStopped, fmt.Sprintf("agent run %s was stopped%s", run.AgentRunId, see)
	case api.AgentRunAgentRunStatusFailed:
		reason := stringValue(run.AgentRunErrorCode)
		if message := stringValue(run.AgentRunErrorMessage); message != "" {
			reason += ": " + message
		}
		if nextStep := agentRunsNextSteps[stringValue(run.AgentRunErrorCode)]; nextStep != "" {
			reason = strings.TrimSuffix(reason, ".") + "; " + nextStep
		}
		return agentRunExitFailed, fmt.Sprintf("agent run %s failed (%s)%s", run.AgentRunId, reason, see)
	default:
		return 1, fmt.Sprintf("agent run %s ended with status %q, which this CLI version does not know; run 'revyl upgrade'%s", run.AgentRunId, run.AgentRunStatus, see)
	}
}

func agentRunsProgressWriter(cmd *cobra.Command) io.Writer {
	if quiet, _ := cmd.Flags().GetBool("quiet"); quiet {
		return io.Discard
	}
	return cmd.ErrOrStderr()
}
