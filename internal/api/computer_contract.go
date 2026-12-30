package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/revyl/cli/internal/orgchoice"
)

const (
	ComputerMaxCommandBytes  = 16_384
	ComputerMaxItems         = 64
	ComputerMaxTimeoutMs     = 300_000
	ComputerMaxExecTimeoutMs = 3_600_000
	ComputerMaxEnvVariables  = 64
	ComputerMaxResponseJSON  = 8 * 1024 * 1024
)

var (
	ComputerMaxOutputBytes = computerSchemaByteCountMaximum(computerValidationSchema, "ComputerFileReadSummary")
	ComputerMaxWriteBytes  = computerSchemaByteCountMaximum(computerValidationSchema, "ComputerFileWriteSummary")
)

func computerSchemaByteCountMaximum(schema []byte, definition string) int {
	var parsed struct {
		Defs map[string]struct {
			Properties struct {
				ByteCount struct {
					Maximum *float64 `json:"maximum"`
				} `json:"byte_count"`
			} `json:"properties"`
		} `json:"$defs"`
	}
	err := json.Unmarshal(schema, &parsed)
	maximum := parsed.Defs[definition].Properties.ByteCount.Maximum
	if err != nil || maximum == nil || *maximum < 1 || *maximum > math.MaxInt32 || *maximum != math.Trunc(*maximum) {
		panic("computer schema " + definition + ".byte_count.maximum must be a positive integer")
	}
	return int(*maximum)
}

var errComputerResponse = errors.New("computer response is invalid; inspect the original run or operation before submitting again")

var errComputerReadFailed = errors.New("computer read failed; inspect the original run or operation before submitting again")

func EncodeComputerBytes(data []byte) string { return base64.URLEncoding.EncodeToString(data) }

func DecodeComputerBytes(encoded string, limit int) ([]byte, error) {
	if limit < 0 || len(encoded) > base64.URLEncoding.EncodedLen(limit) || strings.ContainsAny(encoded, "\r\n\t ") {
		return nil, errComputerResponse
	}
	data, err := base64.URLEncoding.Strict().DecodeString(strings.NewReplacer("+", "-", "/", "_").Replace(encoded))
	if err != nil || len(data) > limit {
		return nil, errComputerResponse
	}
	return data, nil
}

func ValidateComputerPath(path string) error {
	if !utf8.ValidString(path) || len(path) == 0 || len(path) > 1024 || strings.ContainsAny(path, "\\:") {
		return errors.New("computer path must be a bounded guest-relative path")
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." {
			return errors.New("computer path must be a bounded guest-relative path")
		}
	}
	for _, char := range path {
		if char < 32 || char == 127 {
			return errors.New("computer path must not contain control characters")
		}
	}
	return nil
}

func ValidateComputerCommand(request ComputerCommandRequest) error {
	if request.ComputerSessionId == uuid.Nil || request.RequestId == uuid.Nil {
		return errors.New("computer and request IDs must be nonzero UUIDs")
	}
	command, err := request.Command.ValueByDiscriminator()
	if err != nil {
		return errors.New("computer command kind is invalid")
	}
	var timeout *int
	switch command := command.(type) {
	case ComputerExec:
		if err := ValidateComputerExec(command); err != nil {
			return err
		}
		if command.TimeoutMs != nil && (*command.TimeoutMs < 1 || *command.TimeoutMs > ComputerMaxExecTimeoutMs) {
			return errors.New("computer exec timeout must be 1 to 3600000 milliseconds")
		}
	case ComputerFileRead:
		timeout = command.TimeoutMs
		if err := ValidateComputerPath(command.Path); err != nil {
			return err
		}
		if command.MaxBytes != nil && (*command.MaxBytes < 1 || *command.MaxBytes > ComputerMaxOutputBytes) {
			return fmt.Errorf("computer read limit must be 1 to %d bytes", ComputerMaxOutputBytes)
		}
	case ComputerFileWrite:
		timeout = command.TimeoutMs
		if err := ValidateComputerPath(command.Path); err != nil {
			return err
		}
		if _, err := DecodeComputerBytes(command.Data, ComputerMaxWriteBytes); err != nil {
			return fmt.Errorf("computer file data is invalid or exceeds %d bytes", ComputerMaxWriteBytes)
		}
	case ComputerFileStat:
		timeout = command.TimeoutMs
		if err := ValidateComputerPath(command.Path); err != nil {
			return err
		}
	case ComputerProcessList:
		timeout = command.TimeoutMs
		if command.MaxItems != nil && (*command.MaxItems < 1 || *command.MaxItems > ComputerMaxItems) {
			return errors.New("computer process limit must be 1 to 64 items")
		}
	case ComputerProcessInspect:
		timeout = command.TimeoutMs
		if command.Handle.ComputerSessionId != request.ComputerSessionId || command.Handle.HandleId == uuid.Nil {
			return errors.New("computer process handle must belong to the selected run")
		}
	case ComputerProcessTerminate:
		timeout = command.TimeoutMs
		if command.Handle.ComputerSessionId != request.ComputerSessionId || command.Handle.HandleId == uuid.Nil {
			return errors.New("computer process handle must belong to the selected run")
		}
	default:
		return errors.New("computer command kind is invalid")
	}
	if timeout != nil && (*timeout < 1 || *timeout > ComputerMaxTimeoutMs) {
		return errors.New("computer timeout must be 1 to 300000 milliseconds")
	}
	return nil
}

var computerEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

func ValidateComputerExec(command ComputerExec) error {
	if len(command.Argv) < 1 || len(command.Argv) > ComputerMaxItems || command.Argv[0] == "" {
		return errors.New("computer exec requires 1 to 64 arguments and a nonempty executable")
	}
	var count int
	for _, arg := range command.Argv {
		if !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) {
			return errors.New("computer exec arguments must be UTF-8 without NUL")
		}
		count += len(arg)
	}
	if command.Cwd != nil {
		if *command.Cwd == "" || len(*command.Cwd) > 1024 || !utf8.ValidString(*command.Cwd) || strings.ContainsRune(*command.Cwd, 0) {
			return errors.New("computer exec working directory must be 1 to 1024 UTF-8 bytes without NUL")
		}
		count += len(*command.Cwd)
	}
	if command.Env != nil {
		if len(*command.Env) > ComputerMaxEnvVariables {
			return fmt.Errorf("computer exec accepts at most %d environment variables", ComputerMaxEnvVariables)
		}
		for name, value := range *command.Env {
			if !computerEnvName.MatchString(name) {
				return fmt.Errorf("computer exec environment variable name %q must match [A-Za-z_][A-Za-z0-9_]* (at most 128 characters)", name)
			}
			if !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
				return fmt.Errorf("computer exec environment variable %s must be UTF-8 without NUL", name)
			}
			count += len(name) + len(value)
		}
	}
	if command.Stdin != nil {
		data, err := DecodeComputerBytes(*command.Stdin, ComputerMaxCommandBytes)
		if err != nil {
			return errors.New("computer stdin is invalid or exceeds the byte limit")
		}
		count += len(data)
	}
	if count > ComputerMaxCommandBytes {
		return errors.New("computer argv, stdin, working directory and environment exceed 16384 bytes")
	}
	return nil
}

func readComputerBody(response *http.Response, requestErr error) ([]byte, error) {
	if requestErr != nil {
		var mismatch *orgchoice.MismatchError
		if errors.Is(requestErr, ErrComputerOutcomeUnconfirmed) || errors.As(requestErr, &mismatch) {
			return nil, requestErr
		}
		return nil, errComputerReadFailed
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, ComputerMaxResponseJSON+1))
	if err != nil || len(body) > ComputerMaxResponseJSON {
		return nil, errComputerResponse
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusAccepted {
		if edgeErr := edgeBlockedError(response, body); edgeErr != nil {
			return nil, edgeErr
		}
		if refusal := parseAPIErrorBody(response.StatusCode, body); isOrganizationRefusal(refusal) || refusal.BillingReason == BillingReasonNoFreeMinutes {
			return nil, refusal
		}
		if response.StatusCode == http.StatusUpgradeRequired {
			var upgrade struct {
				Code string `json:"code"`
			}
			if json.Unmarshal(body, &upgrade) == nil && upgrade.Code == "cli_upgrade_required" {
				upgradeErr := &APIError{
					StatusCode: response.StatusCode,
					Code:       upgrade.Code,
					Message:    "this Revyl CLI version is no longer supported",
					Hint:       "Run 'revyl upgrade', then retry.",
				}
				explainDevBuildUpgradeRequired(upgradeErr)
				return nil, upgradeErr
			}
		}
		refusal := &APIError{StatusCode: response.StatusCode}
		var safe ComputerAPIError
		if decodeComputerJSON(body, &safe, "detail") == nil {
			code, _ := safe.Detail.AsComputerAPIErrorDetail0()
			switch string(code) {
			case "inaccessible", "invalid_request", "request_conflict", "run_conflict", "owner_unavailable", "run_closed", "operation_limit", "invalid_handle", "operation_not_found", "evidence_conflict", "evidence_unavailable", "start_failed", "runtime_unavailable", "outcome_unknown", "computer_limit", "computer_not_enabled", "persistent_computers_not_enabled", "display_unsupported", "lifetime_unsupported", "unauthenticated", "forbidden", "authentication_unavailable", "screen_control_held", "screen_input_unavailable", "screen_unavailable", "screen_input_uncertain", "screen_text_unsupported", "screen_point_outside", "screen_key_unsupported", "screen_target_not_found", "screen_target_unavailable", "screen_ax_unsupported", "screen_ax_unavailable", "screen_ax_act_unsupported", "screen_ax_ref_stale", "screen_ax_ref_unknown", "screen_ax_action_unsupported", "screen_ax_text_not_found", "screen_ax_not_focused", "exec_options_unsupported", "exec_stream_unsupported", "extend_unsupported", "computer_long_limit", "computer_not_persistent", "saved_disk_unavailable", "saved_disk_expired", "computer_not_stopped", "saved_disk_not_durable", "snapshot_name_taken", "computer_name_taken", "snapshot_expired", "repository_unavailable", "session_profile_running", "step_engine_unavailable", "step_engine_busy", "inference_unavailable", "inference_not_enabled", "persistent_computer_limit", "snapshot_limit", "transfer_not_found", "host_pin_forbidden", "host_unavailable", "sku_unsupported", "sku_unavailable", "computer_restarting", "remote_access_not_enabled", "connection_limit", "connection_unavailable", "connection_ended":
				refusal.Code, refusal.Message = string(code), "computer request refused: "+string(code)
				if refusal.Code == "lifetime_unsupported" && safe.MaxTimeoutSeconds != nil && *safe.MaxTimeoutSeconds > 0 {
					refusal.Message = "no computer host can run that long yet; request a timeout of " + wholeDuration(time.Duration(*safe.MaxTimeoutSeconds)*time.Second) + " or less"
				}
				if refusal.Code == "invalid_request" && safe.MinTimeoutSeconds != nil && *safe.MinTimeoutSeconds > 0 {
					minimum := wholeDuration(time.Duration(*safe.MinTimeoutSeconds) * time.Second)
					refusal.Message = "a persistent computer stops to save its disk before its lifetime ends, so it needs a timeout of at least " + minimum
					refusal.Hint = "Pass --timeout " + minimum + " or longer."
				}
				if refusal.Code == "invalid_request" && safe.MinTimeoutSeconds == nil && safe.Errors != nil {
					for _, issue := range *safe.Errors {
						if computerRefusalNameValid(issue.Field) && computerRefusalNameValid(issue.Message) {
							refusal.ValidationIssues = append(refusal.ValidationIssues, APIValidationIssue{Field: issue.Field, Message: issue.Message, Type: issue.Reason})
						}
					}
					if len(refusal.ValidationIssues) > 0 {
						first := refusal.ValidationIssues[0]
						refusal.Message = "computer request refused: invalid_request: " + first.Field + ": " + first.Message
					}
				}
				if refusal.Code == "run_conflict" && safe.Reason != nil && *safe.Reason == ComputerAPIErrorReasonPreviousRunSettling {
					refusal.RefusalReason = string(ComputerAPIErrorReasonPreviousRunSettling)
					refusal.RetryAfter = ParseRetryAfter(response.Header.Get("Retry-After"))
					refusal.Message = "the computer's last run is still stopping, so nothing was started"
					refusal.Hint = "Retry the start in " + computerRetryWait(refusal.RetryAfter, 15*time.Second) + "."
				}
				if repository := safe.Repository; refusal.Code == "repository_unavailable" && repository != nil && computerRefusalNameValid(*repository) {
					branch := "the default branch"
					if name := safe.GitBranchName; name != nil && computerRefusalNameValid(*name) {
						branch = fmt.Sprintf("branch %q", *name)
					}
					refusal.Message = fmt.Sprintf("Revyl couldn't read %s of %s for the session profile right now", branch, *repository)
					refusal.Hint = "Retry the start; if it keeps failing, check Revyl's connection to the repository."
				}
				if refusal.Code == "computer_limit" && safe.DeviceLimit != nil && safe.DevicesInUse != nil && *safe.DeviceLimit >= 0 && *safe.DevicesInUse >= 0 {
					refusal.DeviceLimit, refusal.DevicesInUse = safe.DeviceLimit, safe.DevicesInUse
					refusal.Message = ComputerLimitMessage(*safe.DeviceLimit, *safe.DevicesInUse)
				}
				if message := safe.Message; refusal.Code == "operation_limit" && message != nil && *message != "" && !strings.ContainsFunc(*message, unicode.IsControl) {
					refusal.Message = *message
					refusal.Hint = "Persistent: revyl computer stop C1 --wait, then revyl computer start C1 --wait. Otherwise: revyl computer create."
				}
				if refusal.Code == "start_failed" {
					refusal.Message = "the computer failed to start on Revyl's side"
					refusal.Hint = "Start it again; contact support if this keeps happening."
				}
				if refusal.Code == "runtime_unavailable" {
					refusal.RetryAfter = ParseRetryAfter(response.Header.Get("Retry-After"))
					if safe.Reason != nil && *safe.Reason == ComputerAPIErrorReasonNoComputerHost {
						refusal.RefusalReason = ComputerNoHostReason
						refusal.Message = "no computer host can take a new computer right now (capacity), so no computer was created"
						refusal.Hint = "Retry in " + computerRetryWait(refusal.RetryAfter, 30*time.Second) + ". If it keeps happening for minutes, check which Revyl backend this CLI targets: a local development backend usually has no computer hosts."
					} else {
						refusal.Message = "a temporary problem on Revyl's side stopped this request, so nothing was created or changed"
						refusal.Hint = "Retry in " + computerRetryWait(refusal.RetryAfter, 5*time.Second) + "."
					}
				}
				if refusal.Code == "outcome_unknown" {
					refusal.Message = "Revyl couldn't read this step's outcome right now; it may still be running"
					refusal.Hint = "Read it again in a few seconds; don't submit the command again under a new request ID."
				}
				if refusal.Code == "session_profile_running" {
					refusal.Message = "the computer is still running its session profile; retry once revyl computer get shows it succeeded"
				}
				if refusal.Code == "computer_restarting" {
					refusal.RetryAfter = ParseRetryAfter(response.Header.Get("Retry-After"))
					refusal.Message = "the computer's operating system is restarting, so nothing was run; it keeps its ID and files"
					refusal.Hint = "Retry in " + computerRetryWait(refusal.RetryAfter, 10*time.Second) + "; revyl computer get shows Restarting until it is back."
				}
				if refusal.Code == "computer_not_enabled" && safe.UnlocksWithCard != nil {
					refusal.UnlocksWithCard = *safe.UnlocksWithCard
				}
				if refusal.Code == "screen_input_uncertain" {
					refusal.Message += "; take a screenshot before acting again"
				}
				if refusal.Code == "screen_key_unsupported" {
					refusal.Message = "this computer can't press those keys, so nothing was pressed"
					refusal.Hint = "Name keys like cmd+s, Return or Escape. A Mac computer saved from an older image can't press Home, End, Page Up or Page Down: scroll, or use cmd with an arrow key. A Linux computer refuses ctrl+alt with F1 to F12."
				}
				if refusal.Code == "screen_target_not_found" || refusal.Code == "screen_target_unavailable" {
					refusal.Message += "; nothing was clicked"
				}
				if refusal.Code == "screen_ax_unsupported" {
					refusal.Message = "this computer can't list its window's accessibility elements: it needs a Mac computer on a host that reads its accessibility tree"
					refusal.Hint = "Take a screenshot instead."
				}
				if refusal.Code == "screen_ax_unavailable" {
					refusal.Message = "this computer's accessibility reader didn't answer yet, so there is no list of its window's elements"
					refusal.Hint = "Retry in a few seconds; the first read on a computer starts its reader."
				}
				if refusal.Code == "screen_ax_act_unsupported" {
					refusal.Message = "this computer can't act on its window's elements by ref: it needs a Mac computer on a host that runs AX actions"
					refusal.Hint = "Describe the target in words instead."
				}
				if refusal.Code == "screen_ax_ref_stale" || refusal.Code == "screen_ax_ref_unknown" {
					refusal.Message = "that ref is not in the computer's current element list, or the list was read before the last input; nothing was done"
					refusal.Hint = "Run revyl computer ax again and use a ref from it."
				}
				if refusal.Code == "screen_ax_action_unsupported" {
					refusal.Message = "that element does not take this action: it lists no such action, is not editable, or is a password field; nothing was done"
					refusal.Hint = "Check its actions with revyl computer ax, or describe the target in words."
				}
				if refusal.Code == "screen_ax_text_not_found" {
					refusal.Message = "that element's text does not hold the text to select with that --prefix and --suffix; nothing was done"
					refusal.Hint = "Read its value with revyl computer ax --json."
				}
				if refusal.Code == "screen_ax_not_focused" {
					refusal.Message = "that element did not take focus, so nothing was typed"
					refusal.Hint = "Click it, then type with no ref, or use --replace."
				}
				if refusal.Code == "step_engine_unavailable" {
					refusal.Message = "this computer's own vision model is not answering, and no hosted answer was available"
					refusal.Hint = "Check its model with revyl computer get, or omit --engine local to fall back to Revyl's hosted model."
				}
				if refusal.Code == "step_engine_busy" {
					refusal.Message = "this computer's own vision model is answering another step, so this step did nothing"
					refusal.Hint = "The model answers one step at a time: send this computer's steps one at a time, or retry."
				}
				if refusal.Code == "inference_unavailable" {
					refusal.Message = "no computer host with its own vision model is up right now, so no computer was created"
					refusal.Hint = InferenceUnavailableCreateHint
				}
				if refusal.Code == "inference_not_enabled" {
					refusal.Message = "local inference needs a paid plan, so no computer was created"
					refusal.Hint = "Upgrade your organization's plan, or create the computer without --inference."
				}
				if refusal.Code == "host_pin_forbidden" {
					refusal.Message = "this organization may not pin a computer to a host, so nothing was created or started"
					refusal.Hint = "Retry without --host."
				}
				if refusal.Code == "host_unavailable" {
					refusal.Message = "the pinned host can't serve this request right now, and Revyl doesn't fall back to another host, so nothing was created or started"
					refusal.Hint = "Retry later, pin another host, or retry without --host."
				}
				if refusal.Code == "sku_unsupported" {
					served := make([]string, 0)
					if safe.Skus != nil {
						for _, sku := range *safe.Skus {
							if ValidComputerSku(sku) {
								served = append(served, sku)
							}
						}
					}
					refusal.Message = "no computer host serves that SKU, so nothing was created"
					if len(served) > 0 {
						refusal.Message += "; hosts serve " + strings.Join(served, ", ")
					} else {
						refusal.Message += "; no host advertises a SKU right now"
					}
					refusal.Hint = "Pick one from revyl computer skus, or create the computer without --sku."
				}
				if refusal.Code == "sku_unavailable" {
					refusal.Message = "no host of that SKU is free right now, so nothing was created or started"
					refusal.Hint = "Retry later, or pick another SKU from revyl computer skus."
				}
				inferenceCapacity := refusal.Code == "inference_unavailable"
				if offer := safe.Offer; (refusal.Code == "computer_limit" || refusal.UnlocksWithCard || inferenceCapacity) && offer != nil && offer.Action.Valid() && strings.HasPrefix(offer.BillingUrl, "https://") {
					nextStep := BillingNextStep(BillingAction(offer.Action), offer.BillingUrl)
					if step := strings.TrimSpace(offer.Message); step != "" && len(step) <= computerLimitOfferMaxMessage && !strings.ContainsAny(step, "\n\r") {
						nextStep = step + ": " + offer.BillingUrl
					}
					if inferenceCapacity {
						refusal.EnterpriseURL = offer.BillingUrl
						refusal.Hint += " " + nextStep
					} else {
						refusal.BillingURL = offer.BillingUrl
						refusal.BillingAction = BillingAction(offer.Action)
						refusal.Hint = nextStep
					}
				}
			default:
				coded := safe.Code != nil && computerRefusalCodePattern.MatchString(string(*safe.Code))
				if coded {
					refusal.Code, refusal.Message = string(*safe.Code), "computer request refused: "+string(*safe.Code)
				}
				if sentence := strings.TrimSpace(string(code)); (response.StatusCode == http.StatusUnprocessableEntity || coded && response.StatusCode == http.StatusNotFound) && sentence != "" && len(sentence) <= computerRefusalMaxSentence && !strings.ContainsAny(sentence, "\n\r") {
					refusal.Detail = sentence
				}
			}
		}
		if refusal.Code == "" {
			refusal.RetryAfter = ParseRetryAfter(response.Header.Get("Retry-After"))
			refusal.Message, refusal.Hint = uncodedComputerRefusalExplanation(response, refusal.RetryAfter, refusal.Detail != "")
		}
		return nil, refusal
	}
	return body, nil
}

// uncodedComputerRefusalExplanation says what an answer carrying no code the
// CLI knows means, from its HTTP status: who failed, and whether a retry can
// help. A failed mutation may still have taken effect, so only a read is
// safe to retry blindly.
func uncodedComputerRefusalExplanation(response *http.Response, retryAfter time.Duration, detailGiven bool) (message, hint string) {
	status := strings.TrimSpace(fmt.Sprintf("HTTP %d %s", response.StatusCode, http.StatusText(response.StatusCode)))
	switch {
	case response.StatusCode >= http.StatusInternalServerError:
		message = "Revyl's API failed this computer request with " + status
		hint = "The failure is on Revyl's side, so a retry can help: retry in " + computerRetryWait(retryAfter, 5*time.Second) + ", and contact support@revyl.ai if it keeps failing."
		if response.Request != nil && response.Request.Method != http.MethodGet {
			hint = "The failure is on Revyl's side, and the request may still have taken effect: check the computer before you retry, and contact support@revyl.ai if it keeps failing."
		}
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusPaymentRequired:
		message, hint = "Revyl refused this computer request with "+status, authHintForStatus(response.StatusCode, "")
	case response.StatusCode == http.StatusTooManyRequests || response.StatusCode == http.StatusRequestTimeout:
		message, hint = "Revyl refused this computer request with "+status, "A retry can help: retry in "+computerRetryWait(retryAfter, 5*time.Second)+"."
	default:
		message, hint = "Revyl refused this computer request with "+status, "Retrying the same request won't help; contact support@revyl.ai if it should have worked."
	}
	if !detailGiven {
		message += " and gave no reason"
	}
	return message, hint
}

const computerRefusalMaxSentence = 500

var computerRefusalCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func computerRefusalNameValid(name string) bool {
	return name != "" && len(name) <= 255 && !strings.ContainsFunc(name, unicode.IsControl)
}

const computerLimitOfferMaxMessage = 160

// InferenceUnavailableCreateHint is the inference_unavailable hint before any
// Enterprise step the refusal names.
const InferenceUnavailableCreateHint = "Retry later, or create the computer without --inference."

const ComputerNoHostReason = string(ComputerAPIErrorReasonNoComputerHost)

func computerRetryWait(retryAfter, fallback time.Duration) string {
	if retryAfter <= 0 || retryAfter > 10*time.Minute {
		retryAfter = fallback
	}
	return "about " + wholeDuration(retryAfter.Round(time.Second))
}

func decodeComputerJSON(body []byte, target any, required ...string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return errComputerResponse
	}
	for _, key := range required {
		if value, ok := fields[key]; !ok || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return errComputerResponse
		}
	}
	if err := json.Unmarshal(body, target); err != nil {
		return errComputerResponse
	}
	return nil
}

func readComputerReport(response *http.Response, requestErr error, id uuid.UUID) (*ComputerReport, error) {
	body, err := readComputerBody(response, requestErr)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, errComputerResponse
	}
	return decodeComputerReport(body, id)
}

func decodeComputerReport(body []byte, id uuid.UUID) (*ComputerReport, error) {
	var report ComputerReport
	var raw struct {
		Steps []map[string]json.RawMessage `json:"steps"`
	}
	if validateComputerResponseSchema(body, "ComputerReport") != nil || decodeComputerJSON(body, &report) != nil || json.Unmarshal(body, &raw) != nil || report.ComputerSessionId != id || report.ReportId == uuid.Nil || report.OrgId == uuid.Nil {
		return nil, errComputerResponse
	}
	for _, step := range raw.Steps {
		if _, ok := step["command_display"]; ok {
			return nil, errComputerResponse
		}
	}
	if !validComputerReportStates(report) {
		return nil, errComputerResponse
	}
	return &report, nil
}

func readComputerReportDetail(response *http.Response, requestErr error, id uuid.UUID) (*ComputerReportDetail, error) {
	detail, _, err := readComputerReportDetailAndReport(response, requestErr, id)
	return detail, err
}

func readComputerReportDetailAndReport(response *http.Response, requestErr error, id uuid.UUID) (*ComputerReportDetail, *ComputerReport, error) {
	body, err := readComputerBody(response, requestErr)
	if err != nil {
		return nil, nil, err
	}
	var detail ComputerReportDetail
	if response.StatusCode != http.StatusOK || validateComputerResponseSchema(body, "ComputerReportDetail") != nil || decodeComputerJSON(body, &detail) != nil {
		return nil, nil, errComputerResponse
	}
	var fields map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if decoder.Decode(&fields) != nil {
		return nil, nil, errComputerResponse
	}
	if steps, ok := fields["steps"].([]any); ok {
		for _, step := range steps {
			if stepFields, ok := step.(map[string]any); ok {
				delete(stepFields, "command_display")
			}
		}
	}
	reportBody, err := json.Marshal(fields)
	if err != nil {
		return nil, nil, errComputerResponse
	}
	report, err := decodeComputerReport(reportBody, id)
	if err != nil {
		return nil, nil, err
	}
	return &detail, report, nil
}

func readComputerATIF(response *http.Response, requestErr error, id uuid.UUID) (*ComputerATIFTrajectory, error) {
	body, err := readComputerBody(response, requestErr)
	if err != nil {
		return nil, err
	}
	var result ComputerATIFTrajectory
	if response.StatusCode != http.StatusOK || validateComputerResponseSchema(body, "ComputerATIFTrajectory") != nil || decodeComputerJSON(body, &result) != nil || result.SessionId != id || result.TrajectoryId == uuid.Nil {
		return nil, errComputerResponse
	}
	if !validComputerATIF(result) {
		return nil, errComputerResponse
	}
	return &result, nil
}

func readComputerOperation(response *http.Response, requestErr error, id, operationID uuid.UUID, allowPending bool) (*ComputerCommandResponse, error) {
	body, err := readComputerBody(response, requestErr)
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusAccepted {
		if allowPending && json.Valid(body) && bytes.Equal(bytes.TrimSpace(body), []byte("null")) {
			return nil, nil
		}
		return nil, errComputerResponse
	}
	return decodeComputerOperation(body, id, operationID)
}

func decodeComputerOperation(body []byte, id, operationID uuid.UUID) (*ComputerCommandResponse, error) {
	var result ComputerCommandResponse
	if validateComputerResponseSchema(body, "ComputerCommandResponse") != nil || decodeComputerJSON(body, &result, "computer_session_id", "operation_id", "execution", "evidence") != nil || result.ComputerSessionId != id || result.OperationId != operationID || result.Evidence != "recorded" && result.Evidence != "pending" && result.Evidence != "failed" {
		return nil, errComputerResponse
	}
	if _, err := InspectComputerExecution(result); err != nil {
		return nil, err
	}
	return &result, nil
}

type ComputerExecution struct {
	Outcome              string
	Kind                 string
	ErrorCode            string
	ExitCode             *int
	Stdout               []byte
	Stderr               []byte
	Data                 []byte
	Queued               bool
	Terminated           bool
	OutputTruncated      bool
	StdoutByteCount      *int
	StderrByteCount      *int
	OutOfMemoryKillCount *int
	SizeBytes            *int
}

func InspectComputerExecution(response ComputerCommandResponse) (ComputerExecution, error) {
	var info ComputerExecution
	outcome, err := response.Execution.Discriminator()
	if err != nil {
		return info, errComputerResponse
	}
	info.Outcome = outcome
	switch outcome {
	case "succeeded":
		var result ComputerSucceeded
		if decodeComputerJSON(response.Execution.union, &result, "outcome", "result") != nil {
			return info, errComputerResponse
		}
		info, err = inspectComputerResult(result.Result.union, response.ComputerSessionId)
		info.Outcome = outcome
		if err != nil || info.ExitCode != nil && *info.ExitCode != 0 {
			return info, errComputerResponse
		}
	case "failed":
		var result ComputerFailed
		if decodeComputerJSON(response.Execution.union, &result, "outcome", "error_code") != nil {
			return info, errComputerResponse
		}
		info.ErrorCode = string(result.ErrorCode)
		if result.ErrorCode == "exec_nonzero" && result.Result != nil {
			data, _ := json.Marshal(result.Result)
			info, err = inspectComputerResult(data, response.ComputerSessionId, "exec")
			info.Outcome, info.ErrorCode = outcome, string(result.ErrorCode)
			if err != nil || info.ExitCode == nil || *info.ExitCode == 0 {
				return info, errComputerResponse
			}
		} else if result.Result != nil || result.ErrorCode != "not_found" && result.ErrorCode != "access_denied" {
			return info, errComputerResponse
		}
	case "timed_out":
		var result ComputerTimedOut
		if decodeComputerJSON(response.Execution.union, &result, "outcome", "termination") != nil || computerString(result.ErrorCode, "timed_out") != "timed_out" || result.Termination != "confirmed" && result.Termination != "unknown" {
			return info, errComputerResponse
		}
		info.Queued = result.Queued != nil && *result.Queued
		if info.Queued && (result.Termination != "confirmed" || result.ObservedExitCode != nil) {
			return info, errComputerResponse
		}
	case "unknown":
		var result ComputerUnknown
		if decodeComputerJSON(response.Execution.union, &result, "outcome", "error_code") != nil || computerString(result.Termination, "unknown") != "confirmed" && computerString(result.Termination, "unknown") != "unknown" {
			return info, errComputerResponse
		}
		switch result.ErrorCode {
		case "lost_ack", "executor_error", "invalid_executor_result", "owner_lost", "stopped", "start_evidence_failed":
		default:
			return info, errComputerResponse
		}
		info.ErrorCode = string(result.ErrorCode)
		info.Terminated = computerString(result.Termination, "unknown") == "confirmed"
	default:
		return info, errComputerResponse
	}
	return info, nil
}

func inspectComputerResult(body []byte, id uuid.UUID, defaultKind ...string) (ComputerExecution, error) {
	var info ComputerExecution
	var discriminator struct {
		Kind string `json:"kind"`
	}
	if json.Unmarshal(body, &discriminator) != nil {
		return info, errComputerResponse
	}
	info.Kind = discriminator.Kind
	if info.Kind == "" && len(defaultKind) == 1 {
		info.Kind = defaultKind[0]
	}
	switch info.Kind {
	case "exec":
		var result ComputerExecResult
		if decodeComputerJSON(body, &result, "exit_code") != nil || result.ExitCode < -255 || result.ExitCode > 255 {
			return info, errComputerResponse
		}
		stdout, err := DecodeComputerBytes(computerString(result.Stdout, ""), ComputerMaxOutputBytes)
		if err != nil {
			return info, err
		}
		stderr, err := DecodeComputerBytes(computerString(result.Stderr, ""), ComputerMaxOutputBytes-len(stdout))
		if err != nil {
			return info, err
		}
		info.Stdout, info.Stderr, info.ExitCode = stdout, stderr, &result.ExitCode
		info.OutputTruncated = result.OutputTruncated != nil && *result.OutputTruncated
		info.StdoutByteCount, info.StderrByteCount = result.StdoutByteCount, result.StderrByteCount
		info.OutOfMemoryKillCount = result.OutOfMemoryKillCount
	case "file_read":
		var result ComputerFileReadResult
		if decodeComputerJSON(body, &result, "kind", "data") != nil {
			return info, errComputerResponse
		}
		data, err := DecodeComputerBytes(result.Data, ComputerMaxOutputBytes)
		if err != nil {
			return info, err
		}
		info.Data = data
	case "file_write":
		var result ComputerFileWriteResult
		if decodeComputerJSON(body, &result, "kind", "byte_count") != nil || result.ByteCount < 0 || result.ByteCount > ComputerMaxWriteBytes {
			return info, errComputerResponse
		}
	case "file_stat":
		var result ComputerFileStatResult
		if decodeComputerJSON(body, &result, "kind", "file_kind", "size_bytes") != nil || result.SizeBytes < 0 || result.FileKind != "file" && result.FileKind != "directory" {
			return info, errComputerResponse
		}
		info.SizeBytes = &result.SizeBytes
	case "process_list":
		var result ComputerProcessListResult
		if decodeComputerJSON(body, &result, "kind", "processes") != nil || len(result.Processes) > ComputerMaxItems {
			return info, errComputerResponse
		}
		seen := make(map[uuid.UUID]bool)
		for _, process := range result.Processes {
			if !validComputerProcess(process, id) || seen[process.Handle.HandleId] {
				return info, errComputerResponse
			}
			seen[process.Handle.HandleId] = true
		}
	case "process_inspect":
		var result ComputerProcessInspectResult
		if decodeComputerJSON(body, &result, "kind", "process") != nil || !validComputerProcess(result.Process, id) {
			return info, errComputerResponse
		}
	case "process_terminate":
		var result ComputerProcessTerminateResult
		if decodeComputerJSON(body, &result, "kind") != nil || computerString(result.Termination, "confirmed") != "confirmed" {
			return info, errComputerResponse
		}
	default:
		return info, errComputerResponse
	}
	return info, nil
}

func validComputerProcess(process ComputerProcessInfo, id uuid.UUID) bool {
	return process.Handle.ComputerSessionId == id && process.Handle.HandleId != uuid.Nil &&
		(process.State == "running" && process.ExitCode == nil || process.State == "exited") &&
		(process.ExitCode == nil || *process.ExitCode >= -255 && *process.ExitCode <= 255)
}

func wholeDuration(d time.Duration) string {
	text := d.String()
	if strings.HasSuffix(text, "m0s") {
		text = strings.TrimSuffix(text, "0s")
	}
	if strings.HasSuffix(text, "h0m") {
		text = strings.TrimSuffix(text, "0m")
	}
	return text
}

// ComputerLimitMessage says a computer_limit refusal's organization device limit and how many slots are in use.
func ComputerLimitMessage(deviceLimit, devicesInUse int) string {
	devices := "devices"
	if deviceLimit == 1 {
		devices = "device"
	}
	return fmt.Sprintf("Your organization can run %d %s at once, and its computers, phone sessions and builds are using %d now, so no computer was created. A slot frees up when one of them ends.", deviceLimit, devices, devicesInUse)
}
