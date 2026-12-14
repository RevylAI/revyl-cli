package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/ui"
)

const modelProviderConnectionAnalyticsDomain = "model_provider_connection"

var connectionDefaultsByModelProvider = map[string]struct {
	modelProviderDisplayName string
	defaultConnectionName    string
}{
	"anthropic": {modelProviderDisplayName: "Anthropic", defaultConnectionName: "Anthropic key"},
	"openai":    {modelProviderDisplayName: "OpenAI", defaultConnectionName: "OpenAI key"},
}

type modelProviderConnectionHeaderArgument struct {
	requestHeaderName         string
	requestHeaderValue        string
	hasCommandLineHeaderValue bool
}

type modelProviderConnectionDeletedOutput struct {
	ModelProvider string `json:"model_provider"`
	Deleted       bool   `json:"deleted"`
}

func newAgentModelProviderConnectionCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "model-provider-connection",
		Short: "Run the agent's model calls on your organization's own Anthropic or OpenAI account",
		Long: `Connect your organization's own Anthropic or OpenAI account, directly or
through a proxy, so the agent's calls to the models the connection serves go
to that account instead of Revyl's, and use no credits. Devices, builds and
everything else a run does are charged as before.

Each organization has at most one connection per provider. Every member can
list them; only an Owner or Admin, signed in or with their own API key, can
set, check or delete one, and an agent run's key never can. A connection's
API key and header values are stored encrypted and never shown again.`,
		Example: `  revyl agent model-provider-connection list
  revyl agent model-provider-connection set anthropic
  revyl agent model-provider-connection check anthropic
  revyl agent model-provider-connection delete anthropic`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	command.AddCommand(
		newAgentModelProviderConnectionListCommand(),
		newAgentModelProviderConnectionSetCommand(),
		newAgentModelProviderConnectionCheckCommand(),
		newAgentModelProviderConnectionDeleteCommand(),
	)
	command.SetFlagErrorFunc(agentRunsFlagError)
	for _, subcommand := range command.Commands() {
		subcommand.SetFlagErrorFunc(agentRunsFlagError)
	}
	return command
}

func newAgentModelProviderConnectionListCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List your organization's model provider connections",
		Long: `List your organization's model provider connections: each one's name, base
URL, the names of the headers it sends and the agent models it serves. It never
shows an API key or a header value. A provider with no connection runs on
Revyl's account and uses credits.`,
		Example: `  revyl agent model-provider-connection list
  revyl agent model-provider-connection list --json`,
		RunE: wrapModelProviderConnectionCommandWithAnalyticsAndErrors(listAgentModelProviderConnections),
	}
}

func newAgentModelProviderConnectionSetCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "set (anthropic | openai)",
		Short: "Connect a model provider, or change its connection",
		Long: `Connect your organization's own Anthropic or OpenAI account, or change the
connection it has. Owner or Admin only.

The API key comes from stdin when you pipe it, otherwise from a masked prompt.
On a saved connection, an empty answer keeps the saved key. A new connection,
and a new --base-url, need the key again, so a saved key never goes to a new
address.

A flag you leave out keeps the saved connection's value. On a new connection
the name is "Anthropic key" or "OpenAI key", the base URL is the provider's own
(https://api.anthropic.com/v1 or https://api.openai.com/v1), it sends no extra
headers, and it serves every agent model of its provider, models Revyl adds
later included. --base-url "" goes back to the provider's own base URL.

--header adds a header to every request, such as a proxy's own access
header; repeat it for more. Its value is stored like the key and never shown
again. Pass --header <name> alone to enter the value at a masked prompt
instead of the command line. A set with --header replaces every saved header.
Changing --base-url drops saved headers unless you pass --header again.
Leaving --header out keeps saved headers when the base URL is unchanged.`,
		Example: `  # Connect Anthropic with your own key, entered at the prompt
  revyl agent model-provider-connection set anthropic

  # Send OpenAI calls through a proxy, the key piped from an environment variable
  printf '%s' "$OPENAI_API_KEY" | revyl agent model-provider-connection set openai \
    --name "LLM proxy" --base-url https://llm-proxy.example.com/v1 --header X-Proxy-Team=mobile

  # Serve only two models through the saved connection; press Enter at the prompt to keep its key
  revyl agent model-provider-connection set anthropic --models claude-opus-5-5,claude-sonnet-5-5`,
		RunE: wrapModelProviderConnectionCommandWithAnalyticsAndErrors(saveAgentModelProviderConnection),
	}
	flags := command.Flags()
	flags.String("name", "", `What your organization calls the connection; a new one is "Anthropic key" or "OpenAI key"`)
	flags.String("base-url", "", "The https URL the provider's paths go under, such as a proxy's; a new connection uses the provider's own")
	flags.StringArray("header", nil, "A header to send with every request, as <name>=<value>, or <name> alone to enter its value at a prompt; repeat for more")
	flags.String("models", "", "all, or a comma-separated list of the provider's agent models from 'revyl agent models'; a new connection serves all")
	return command
}

func newAgentModelProviderConnectionCheckCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "check (anthropic | openai)",
		Short: "Check a connection by listing its endpoint's models",
		Long: `Call the connection's model list with its saved key and headers, and show
which of Revyl's agent models its endpoint lists. Owner or Admin only.

It exits 0 when the endpoint listed its models, and 1 when it refused the key,
didn't answer, answered with something other than a model list, or the base
URL can't be reached; the result prints either way. If this Revyl server does
not answer within 60 seconds, it exits 124; cancellation exits 130.`,
		Example: `  revyl agent model-provider-connection check anthropic
  revyl agent model-provider-connection check openai --json`,
		RunE: wrapModelProviderConnectionCommandWithAnalyticsAndErrors(checkAgentModelProviderConnection),
	}
}

func newAgentModelProviderConnectionDeleteCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "delete (anthropic | openai)",
		Short: "Remove a connection, so its models use Revyl's account and credits again",
		Long: `Remove your organization's connection to a model provider, with its saved key
and headers. The agent's calls to that provider's models go back to Revyl's
account and use credits. Owner or Admin only.`,
		Example: `  revyl agent model-provider-connection delete anthropic`,
		RunE:    wrapModelProviderConnectionCommandWithAnalyticsAndErrors(deleteAgentModelProviderConnection),
	}
}

func wrapModelProviderConnectionCommandWithAnalyticsAndErrors(runE func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: modelProviderConnectionAnalyticsDomain})
		return agentRunsFailureFor(cmd, runE(cmd, args))
	}
}

func parseModelProviderArgument(cmd *cobra.Command, args []string) (string, error) {
	if len(args) != 1 {
		return "", usageErrorf("pass exactly one model provider, anthropic or openai; see: %s --help", cmd.CommandPath())
	}
	modelProvider := strings.ToLower(strings.TrimSpace(args[0]))
	if _, ok := connectionDefaultsByModelProvider[modelProvider]; !ok {
		return "", usageErrorf("unknown model provider %q: pass anthropic or openai", args[0])
	}
	return modelProvider, nil
}

// A server without model provider connections answers like a path that does not
// exist: 404 with no code, or 405.
func explainModelProviderConnectionRequestError(action string, err error) error {
	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		detail := strings.TrimSpace(apiErr.Detail)
		routesMissing := apiErr.StatusCode == http.StatusMethodNotAllowed ||
			(apiErr.StatusCode == http.StatusNotFound && apiErr.Code == "" && (detail == "" || strings.EqualFold(detail, "Not Found")))
		if routesMissing {
			return &agentRunsCommandError{
				message:  fmt.Sprintf("%s: this Revyl server doesn't offer model provider connections yet (HTTP %d)", action, apiErr.StatusCode),
				cause:    err,
				nextStep: "Check that you're using the Revyl server you meant with: revyl auth status. Until it offers them, the agent's model calls run on Revyl's accounts and use credits",
			}
		}
	}
	return agentRunsRequestError(action, err)
}

func listAgentModelProviderConnections(cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		return usageErrorf("revyl agent model-provider-connection list takes no arguments")
	}
	client, err := agentRunsClient(cmd)
	if err != nil {
		return err
	}
	connections, err := client.ListOrganizationModelProviderConnections(cmd.Context())
	if err != nil {
		return explainModelProviderConnectionRequestError("list model provider connections", err)
	}
	if connections.ModelProviderConnections == nil {
		connections.ModelProviderConnections = []api.OrganizationModelProviderConnection{}
	}
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		return writeIndentedJSON(cmd.OutOrStdout(), connections)
	}
	w := cmd.OutOrStdout()
	if len(connections.ModelProviderConnections) == 0 {
		fmt.Fprintln(w, "No model provider connections. The agent's model calls run on Revyl's accounts and use credits.")
	} else {
		rows := make([][]string, 0, len(connections.ModelProviderConnections))
		for _, connection := range connections.ModelProviderConnections {
			requestHeaderNamesText := "-"
			if len(connection.RequestHeaderNames) > 0 {
				requestHeaderNamesText = strings.Join(connection.RequestHeaderNames, ", ")
			}
			rows = append(rows, []string{
				string(connection.ModelProvider),
				connection.ConnectionName,
				connection.BaseUrl,
				requestHeaderNamesText,
				formatServedAgentModels(connection),
				formatAutomationTime(connection.UpdatedAt),
			})
		}
		printAutomationTable(w, []string{"PROVIDER", "NAME", "BASE URL", "HEADERS", "MODELS", "UPDATED"}, rows)
		for _, modelProvider := range []string{"anthropic", "openai"} {
			if !isModelProviderConnectionListed(connections.ModelProviderConnections, modelProvider) {
				fmt.Fprintf(w, "\n%s has no connection: its models run on Revyl's account and use credits.\n", connectionDefaultsByModelProvider[modelProvider].modelProviderDisplayName)
			}
		}
	}
	if connections.CanManageModelProviderConnections {
		fmt.Fprintln(agentRunsProgressWriter(cmd), "Connect or change one with: revyl agent model-provider-connection set (anthropic | openai)")
	} else {
		fmt.Fprintln(agentRunsProgressWriter(cmd), "Only an Owner or Admin of your organization can change them.")
	}
	return nil
}

func isModelProviderConnectionListed(connections []api.OrganizationModelProviderConnection, modelProvider string) bool {
	for _, connection := range connections {
		if string(connection.ModelProvider) == modelProvider {
			return true
		}
	}
	return false
}

func formatServedAgentModels(connection api.OrganizationModelProviderConnection) string {
	if connection.ServesEveryAgentModel {
		return "all, new ones included"
	}
	return strings.Join(connection.ServedAgentModels, ", ")
}

func parseModelProviderConnectionModels(servedAgentModelsArgument string) (bool, []string, error) {
	if strings.EqualFold(strings.TrimSpace(servedAgentModelsArgument), "all") {
		return true, []string{}, nil
	}
	servedAgentModels := []string{}
	for _, model := range strings.Split(servedAgentModelsArgument, ",") {
		if model = strings.TrimSpace(model); model != "" {
			servedAgentModels = append(servedAgentModels, model)
		}
	}
	if len(servedAgentModels) == 0 {
		return false, nil, usageErrorf("--models takes all, or a comma-separated list of agent models from 'revyl agent models'")
	}
	for _, model := range servedAgentModels {
		if strings.EqualFold(model, "all") {
			return false, nil, usageErrorf("--models takes either all or a list of agent models, not both")
		}
	}
	return false, servedAgentModels, nil
}

func parseModelProviderConnectionHeaders(requestHeaderArguments []string) ([]modelProviderConnectionHeaderArgument, error) {
	parsedRequestHeaderArguments := make([]modelProviderConnectionHeaderArgument, 0, len(requestHeaderArguments))
	for _, requestHeaderArgument := range requestHeaderArguments {
		requestHeaderName, requestHeaderValue, hasValueSeparator := strings.Cut(requestHeaderArgument, "=")
		requestHeaderName = strings.TrimSpace(requestHeaderName)
		requestHeaderValue = strings.TrimSpace(requestHeaderValue)
		if requestHeaderName == "" {
			return nil, usageErrorf("--header takes <name>=<value>, or <name> alone to enter the value at a prompt")
		}
		if hasValueSeparator && requestHeaderValue == "" {
			return nil, usageErrorf("--header has an empty value: pass <name>=<value>, or <name> alone to enter the value at a prompt")
		}
		parsedRequestHeaderArguments = append(parsedRequestHeaderArguments, modelProviderConnectionHeaderArgument{
			requestHeaderName:         requestHeaderName,
			requestHeaderValue:        requestHeaderValue,
			hasCommandLineHeaderValue: hasValueSeparator,
		})
	}
	return parsedRequestHeaderArguments, nil
}

func saveAgentModelProviderConnection(cmd *cobra.Command, args []string) error {
	modelProvider, err := parseModelProviderArgument(cmd, args)
	if err != nil {
		return err
	}
	modelProviderDefaults := connectionDefaultsByModelProvider[modelProvider]
	flags := cmd.Flags()
	requestHeaderArguments, _ := flags.GetStringArray("header")
	parsedRequestHeaderArguments, err := parseModelProviderConnectionHeaders(requestHeaderArguments)
	if err != nil {
		return err
	}
	var servesEveryAgentModel bool
	var servedAgentModels []string
	if flags.Changed("models") {
		servedAgentModelsArgument, _ := flags.GetString("models")
		if servesEveryAgentModel, servedAgentModels, err = parseModelProviderConnectionModels(servedAgentModelsArgument); err != nil {
			return err
		}
	}
	stdinIsTerminal := term.IsTerminal(int(os.Stdin.Fd()))
	for _, requestHeaderArgument := range parsedRequestHeaderArguments {
		if !requestHeaderArgument.hasCommandLineHeaderValue && !stdinIsTerminal {
			return usageErrorf("--header needs its value at a prompt, which needs a terminal: pass <name>=<value> instead")
		}
	}

	client, err := agentRunsClient(cmd)
	if err != nil {
		return err
	}
	connections, err := client.ListOrganizationModelProviderConnections(cmd.Context())
	if err != nil {
		return explainModelProviderConnectionRequestError("read model provider connections", err)
	}
	if !connections.CanManageModelProviderConnections {
		return &agentRunsCommandError{
			message:  "set model provider connection: only an Owner or Admin of this organization, signed in or through their own API key, can save, check or delete its model provider connections",
			code:     string(api.AgentApiErrorCodeOrganizationModelProviderConnectionWriteForbidden),
			nextStep: agentRunsNextSteps[string(api.AgentApiErrorCodeOrganizationModelProviderConnectionWriteForbidden)],
		}
	}
	var savedConnection *api.OrganizationModelProviderConnection
	for index := range connections.ModelProviderConnections {
		if string(connections.ModelProviderConnections[index].ModelProvider) == modelProvider {
			savedConnection = &connections.ModelProviderConnections[index]
		}
	}

	var requestedBaseURL *string
	isBaseURLChanged := false
	if flags.Changed("base-url") {
		baseURL, _ := flags.GetString("base-url")
		baseURL = strings.TrimSpace(baseURL)
		requestedBaseURL = &baseURL
		if savedConnection != nil {
			if baseURL == "" {
				isBaseURLChanged = !savedConnection.UsesProviderDefaultBaseUrl
			} else {
				parsedBaseURL, parseError := url.Parse(baseURL)
				isBaseURLChanged = true
				if parseError == nil {
					parsedBaseURL.Scheme = strings.ToLower(parsedBaseURL.Scheme)
					parsedBaseURL.Host = strings.ToLower(parsedBaseURL.Host)
					if parsedBaseURL.Port() == "443" {
						parsedBaseURL.Host = strings.TrimSuffix(parsedBaseURL.Host, ":443")
					}
					parsedBaseURL.Path = strings.TrimRight(parsedBaseURL.Path, "/")
					isBaseURLChanged = parsedBaseURL.String() != savedConnection.BaseUrl
				}
			}
		}
	}

	if savedConnection != nil && stdinIsTerminal {
		if isBaseURLChanged {
			fmt.Fprintf(cmd.ErrOrStderr(), "Enter the %s API key for the new base URL. The saved key is never sent to a new address.\n", modelProviderDefaults.modelProviderDisplayName)
		} else {
			fmt.Fprintf(cmd.ErrOrStderr(), "Enter a new %s API key, or press Enter to keep the saved one.\n", modelProviderDefaults.modelProviderDisplayName)
		}
	}
	modelProviderAPIKey, err := readSecretInput(fmt.Sprintf("the %s API key", modelProviderDefaults.modelProviderDisplayName), true)
	if err != nil {
		return err
	}
	modelProviderAPIKey = strings.TrimSpace(modelProviderAPIKey)
	requestHeaders := []api.OrganizationModelProviderConnectionRequestHeader{}
	hasAnyCommandLineHeaderValue := false
	for _, requestHeaderArgument := range parsedRequestHeaderArguments {
		requestHeaderValue := requestHeaderArgument.requestHeaderValue
		if !requestHeaderArgument.hasCommandLineHeaderValue {
			if requestHeaderValue, err = readSecretInput("the "+requestHeaderArgument.requestHeaderName+" header", false); err != nil {
				return analytics.WithSafeDiagnostic(err, "read model provider connection request header value failed")
			}
			requestHeaderValue = strings.TrimSpace(requestHeaderValue)
			if requestHeaderValue == "" {
				return analytics.WithSafeDiagnostic(usageErrorf("--header needs a value"), "--header needs a value")
			}
		}
		hasAnyCommandLineHeaderValue = hasAnyCommandLineHeaderValue || requestHeaderArgument.hasCommandLineHeaderValue
		requestHeaders = append(requestHeaders, api.OrganizationModelProviderConnectionRequestHeader{RequestHeaderName: requestHeaderArgument.requestHeaderName, RequestHeaderValue: &requestHeaderValue})
	}
	if hasAnyCommandLineHeaderValue {
		ui.PrintWarning("A header value was passed on the command line, where shell history and process listings can record it. Next time pass --header <name> alone and enter its value at the prompt.")
	}

	request := api.OrganizationModelProviderConnectionSaveRequest{ConnectionName: modelProviderDefaults.defaultConnectionName, ServesEveryAgentModel: true}
	if savedConnection != nil {
		request.ConnectionName = savedConnection.ConnectionName
		request.BaseUrl = &savedConnection.BaseUrl
		request.ServesEveryAgentModel = savedConnection.ServesEveryAgentModel
		savedServedAgentModels := append([]string{}, savedConnection.ServedAgentModels...)
		request.ServedAgentModels = &savedServedAgentModels
		savedConnectionID := savedConnection.ConnectionId
		request.ConnectionId = &savedConnectionID
		savedConnectionRevision := savedConnection.ConnectionRevision
		request.ConnectionRevision = &savedConnectionRevision
	}
	if flags.Changed("name") {
		name, _ := flags.GetString("name")
		request.ConnectionName = strings.TrimSpace(name)
	}
	if requestedBaseURL != nil {
		request.BaseUrl = requestedBaseURL
	}
	if flags.Changed("models") {
		request.ServesEveryAgentModel = servesEveryAgentModel
		request.ServedAgentModels = &servedAgentModels
	}
	if len(parsedRequestHeaderArguments) > 0 || isBaseURLChanged {
		request.RequestHeaders = &requestHeaders
	}
	if modelProviderAPIKey != "" {
		request.ApiKey = &modelProviderAPIKey
	}

	connection, err := client.SaveOrganizationModelProviderConnection(cmd.Context(), modelProvider, &request)
	if err != nil {
		return explainModelProviderConnectionRequestError("save model provider connection", err)
	}
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: modelProviderConnectionAnalyticsDomain, DomainStatus: "saved"})
	if isBaseURLChanged && len(parsedRequestHeaderArguments) == 0 && len(savedConnection.RequestHeaderNames) > 0 {
		fmt.Fprintln(cmd.ErrOrStderr(), "Saved headers were dropped because the base URL changed; pass --header again to keep a header.")
	}
	if jsonOutput, _ := flags.GetBool("json"); jsonOutput {
		return analytics.WithSafeDiagnostic(writeIndentedJSON(cmd.OutOrStdout(), connection), "write saved model provider connection failed")
	}
	w := cmd.OutOrStdout()
	fmt.Fprintf(w, "Saved the %s connection %q.\n", modelProviderDefaults.modelProviderDisplayName, connection.ConnectionName)
	fmt.Fprintf(w, "Base URL:  %s\n", connection.BaseUrl)
	if len(connection.RequestHeaderNames) > 0 {
		fmt.Fprintf(w, "Headers:   %s (values are never shown)\n", strings.Join(connection.RequestHeaderNames, ", "))
	}
	fmt.Fprintf(w, "Models:    %s\n", formatServedAgentModels(*connection))
	fmt.Fprintf(agentRunsProgressWriter(cmd), "Check it with: revyl agent model-provider-connection check %s\n", modelProvider)
	return nil
}

func checkAgentModelProviderConnection(cmd *cobra.Command, args []string) error {
	modelProvider, err := parseModelProviderArgument(cmd, args)
	if err != nil {
		return err
	}
	modelProviderDefaults := connectionDefaultsByModelProvider[modelProvider]
	client, err := agentRunsClient(cmd)
	if err != nil {
		return err
	}
	ctx, stopSignals := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	connectionCheckResult, err := client.CheckOrganizationModelProviderConnection(ctx, modelProvider, &api.OrganizationModelProviderConnectionCheckRequest{})
	var apiErr *api.APIError
	if errors.As(err, &apiErr) && apiErr.Code == string(api.AgentApiErrorCodeOrganizationModelProviderConnectionApiKeyRequired) {
		return &agentRunsCommandError{
			message:  fmt.Sprintf("check model provider connection: your organization has no %s connection to check", modelProviderDefaults.modelProviderDisplayName),
			cause:    err,
			nextStep: "Connect one with: revyl agent model-provider-connection set " + modelProvider,
		}
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			checkOutcome := "timed_out"
			exitCode := agentRunExitWaitTimedOut
			message := "check model provider connection timed out waiting for the Revyl server"
			if errors.Is(err, context.Canceled) {
				checkOutcome = "canceled"
				exitCode = agentRunExitInterrupted
				message = "check model provider connection canceled"
			}
			completion := analytics.CommandCompletion{Domain: modelProviderConnectionAnalyticsDomain, DomainStatus: checkOutcome, ExitCode: exitCode}
			return &commandExitError{code: exitCode, err: analytics.CompletedWithExitCode(&agentRunsCommandError{
				message:  message,
				cause:    analytics.WithSafeDiagnostic(err, message),
				nextStep: "Try again with: revyl agent model-provider-connection check " + modelProvider,
			}, completion)}
		}
		return explainModelProviderConnectionRequestError("check model provider connection", err)
	}
	if connectionCheckResult.ListedAgentModels == nil {
		connectionCheckResult.ListedAgentModels = []string{}
	}
	checkOutcome := string(connectionCheckResult.CheckOutcome)
	completion := analytics.CommandCompletion{Domain: modelProviderConnectionAnalyticsDomain, DomainStatus: checkOutcome}
	endpointStatusSuffix := ""
	if connectionCheckResult.EndpointStatusCode != nil {
		endpointStatusSuffix = fmt.Sprintf(" (HTTP %d)", *connectionCheckResult.EndpointStatusCode)
	}
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		if err := writeIndentedJSON(cmd.OutOrStdout(), connectionCheckResult); err != nil {
			return err
		}
	} else if connectionCheckResult.CheckOutcome == api.OrganizationModelProviderConnectionCheckResultCheckOutcomeModelsListed {
		w := cmd.OutOrStdout()
		fmt.Fprintf(w, "The %s connection works: its endpoint lists %d models%s.\n", modelProviderDefaults.modelProviderDisplayName, connectionCheckResult.ListedModelCount, endpointStatusSuffix)
		if len(connectionCheckResult.ListedAgentModels) == 0 {
			fmt.Fprintf(w, "It lists none of Revyl's %s agent models, so the agent's calls through it may fail. See them with: revyl agent models\n", modelProviderDefaults.modelProviderDisplayName)
		} else {
			fmt.Fprintf(w, "Revyl's %s agent models it lists: %s\n", modelProviderDefaults.modelProviderDisplayName, strings.Join(connectionCheckResult.ListedAgentModels, ", "))
		}
	}
	if connectionCheckResult.CheckOutcome == api.OrganizationModelProviderConnectionCheckResultCheckOutcomeModelsListed {
		analytics.SetCommandCompletion(cmd.Context(), completion)
		return nil
	}
	message, nextStep := formatModelProviderConnectionCheckFailure(modelProvider, connectionCheckResult.CheckOutcome, endpointStatusSuffix)
	completion.ExitCode = 1
	return analytics.CompletedWithExitCode(&agentRunsOutputWrittenError{err: analytics.WithSafeDiagnostic(errors.New(message+"\n"+nextStep), "model provider connection check: "+checkOutcome)}, completion)
}

func formatModelProviderConnectionCheckFailure(modelProvider string, checkOutcome api.OrganizationModelProviderConnectionCheckResultCheckOutcome, endpointStatusSuffix string) (string, string) {
	modelProviderDisplayName := connectionDefaultsByModelProvider[modelProvider].modelProviderDisplayName
	setModelProviderConnectionCommand := "revyl agent model-provider-connection set " + modelProvider
	switch checkOutcome {
	case api.OrganizationModelProviderConnectionCheckResultCheckOutcomeKeyRefused:
		return fmt.Sprintf("The %s connection's endpoint refused its API key%s.", modelProviderDisplayName, endpointStatusSuffix),
			"Save the right key with: " + setModelProviderConnectionCommand
	case api.OrganizationModelProviderConnectionCheckResultCheckOutcomeEndpointUnreachable:
		return fmt.Sprintf("Revyl couldn't reach the %s connection's base URL.", modelProviderDisplayName),
			"Check the base URL with: revyl agent model-provider-connection list. Change it with: " + setModelProviderConnectionCommand + " --base-url <https-url>"
	case api.OrganizationModelProviderConnectionCheckResultCheckOutcomeEndpointResponseUnexpected:
		return fmt.Sprintf("The %s connection's endpoint answered%s with something other than a model list.", modelProviderDisplayName, endpointStatusSuffix),
			"Check that the base URL is the one the provider's paths go under, ending like https://api.anthropic.com/v1 does. Change it with: " + setModelProviderConnectionCommand + " --base-url <https-url>"
	case api.OrganizationModelProviderConnectionCheckResultCheckOutcomeBaseUrlInvalid:
		return fmt.Sprintf("The %s connection's base URL isn't a full URL.", modelProviderDisplayName),
			"Change it with: " + setModelProviderConnectionCommand + " --base-url <https-url>"
	case api.OrganizationModelProviderConnectionCheckResultCheckOutcomeBaseUrlNotHttps:
		return fmt.Sprintf("The %s connection's base URL doesn't start with https://.", modelProviderDisplayName),
			"Change it with: " + setModelProviderConnectionCommand + " --base-url <https-url>"
	case api.OrganizationModelProviderConnectionCheckResultCheckOutcomeBaseUrlNotPublic:
		return fmt.Sprintf("The %s connection's base URL doesn't reach a public internet address.", modelProviderDisplayName),
			"Use a base URL that reaches a public address with: " + setModelProviderConnectionCommand + " --base-url <https-url>"
	}
	return fmt.Sprintf("The %s connection's check ended with %q, which this CLI version doesn't know.", modelProviderDisplayName, checkOutcome),
		"Run 'revyl upgrade', then check it again"
}

func deleteAgentModelProviderConnection(cmd *cobra.Command, args []string) error {
	modelProvider, err := parseModelProviderArgument(cmd, args)
	if err != nil {
		return err
	}
	client, err := agentRunsClient(cmd)
	if err != nil {
		return err
	}
	if err := client.DeleteOrganizationModelProviderConnection(cmd.Context(), modelProvider); err != nil {
		return explainModelProviderConnectionRequestError("delete model provider connection", err)
	}
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{Domain: modelProviderConnectionAnalyticsDomain, DomainStatus: "deleted"})
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		return writeIndentedJSON(cmd.OutOrStdout(), modelProviderConnectionDeletedOutput{ModelProvider: modelProvider, Deleted: true})
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Deleted the %s connection. The agent's calls to %s models run on Revyl's account and use credits again.\n", connectionDefaultsByModelProvider[modelProvider].modelProviderDisplayName, connectionDefaultsByModelProvider[modelProvider].modelProviderDisplayName)
	return nil
}
