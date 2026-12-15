package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/api"
	"github.com/revyl/cli/internal/devicesession"
	"github.com/spf13/cobra"
)

const (
	defaultMinTargetSizePt = 24.0
	maxTargetSizePt        = 200.0
)

var deviceAuditCmd = &cobra.Command{
	Use:   "audit",
	Short: "Audit the current screen of a running device for accessibility",
	Long: `Audit the screen a running session shows now. --a11y runs the device's
accessibility rules on the screen's accessibility tree and its pixels; it taps
nothing and changes nothing.

Each finding names its rule, WCAG criterion, conformance level, severity, the
element with its frame in logical units (points on iOS, dp on Android), and any
measured values, such as a text contrast ratio. Touch targets under
--min-target-size fail (WCAG 2.5.8; a target passes when a circle of that
diameter on its center touches no other target). Targets under
--warn-target-size are a minor best-practice warning that cites no WCAG
criterion; the device's default applies unless it is set (44 pt on iOS,
48 dp on Android), and --warn-target-size 0 turns it off. Target sizes are the
elements' accessibility frames, which can be smaller than the area that
responds to touch, so the warning is counted apart from the WCAG findings.

A screen whose accessibility tree is too sparse, or covers too little of the
screen, to support the rules comes back with status not_audited and a reason,
never as a clean result. The device decides whether it can audit; physical
devices and Web sessions cannot.`,
	Example: `  revyl device audit --a11y --session-id <session-id>
  revyl device audit --a11y --json -s 0
  revyl device audit --a11y --min-target-size 24 --warn-target-size 48 --json`,
	Args: cobra.NoArgs,
	RunE: runDeviceAudit,
}

func runDeviceAudit(cmd *cobra.Command, _ []string) error {
	if a11y, _ := cmd.Flags().GetBool("a11y"); !a11y {
		return errors.New("name the audit to run: --a11y")
	}
	minTargetSize, _ := cmd.Flags().GetFloat64("min-target-size")
	warnTargetSize, _ := cmd.Flags().GetFloat64("warn-target-size")
	warnTargetSizeSet := cmd.Flags().Changed("warn-target-size")
	if !isTargetSizeInRange(minTargetSize) {
		return fmt.Errorf("--min-target-size must be more than 0 and at most %g points", maxTargetSizePt)
	}
	if warnTargetSizeSet && warnTargetSize != 0 && !isTargetSizeInRange(warnTargetSize) {
		return fmt.Errorf("--warn-target-size must be more than 0 and at most %g points, or 0 to turn the warning off", maxTargetSizePt)
	}
	if warnTargetSizeSet && warnTargetSize != 0 && warnTargetSize < minTargetSize {
		return errors.New("--warn-target-size must be at least --min-target-size, or 0 to turn the warning off")
	}

	mgr, err := getDeviceSessionMgr(cmd)
	if err != nil {
		return err
	}
	session, err := resolveSessionTarget(cmd, mgr)
	if err != nil {
		return err
	}

	query := url.Values{"min_target_size": {strconv.FormatFloat(minTargetSize, 'f', -1, 64)}}
	if warnTargetSizeSet {
		query.Set("warn_target_size", strconv.FormatFloat(warnTargetSize, 'f', -1, 64))
	}
	body, err := mgr.WorkerRequestOnSession(cmd.Context(), session, "/accessibility_audit?"+query.Encode(), nil)
	if err != nil {
		return fmt.Errorf("auditing the screen failed: %w", explainDeviceAuditWorkerError(err))
	}
	var audit api.DeviceAccessibilityAudit
	if err := json.Unmarshal(body, &audit); err != nil {
		return fmt.Errorf("failed to parse the worker's accessibility audit: %w", err)
	}
	analytics.SetCommandCompletion(cmd.Context(), analytics.CommandCompletion{
		Domain:       "accessibility_audit",
		DomainStatus: deviceAuditDomainStatus(audit),
	})
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		jsonOrPrint(cmd, json.RawMessage(body), "")
		return nil
	}
	fmt.Println(describeDeviceAccessibilityAudit(audit))
	return nil
}

func isTargetSizeInRange(sizePt float64) bool {
	return !math.IsNaN(sizePt) && sizePt > 0 && sizePt <= maxTargetSizePt
}

var knownNotAuditedReasons = map[string]bool{
	"engine_failed":         true,
	"partial":               true,
	"preempted":             true,
	"timed_out":             true,
	"sparse_tree":           true,
	"low_tree_coverage":     true,
	"screen_mismatch":       true,
	"tree_unreadable":       true,
	"screenshot_unreadable": true,
	"capture_failed":        true,
}

func deviceAuditDomainStatus(audit api.DeviceAccessibilityAudit) string {
	if audit.Status == "audited" {
		return "audited"
	}
	if audit.NotAuditedReason == nil {
		return "not_audited"
	}
	if !knownNotAuditedReasons[*audit.NotAuditedReason] {
		return "not_audited:unknown"
	}
	return "not_audited:" + *audit.NotAuditedReason
}

func describeDeviceAccessibilityAudit(audit api.DeviceAccessibilityAudit) string {
	nodes := 0
	if audit.NodeCount != nil {
		nodes = *audit.NodeCount
	}
	if audit.Status != "audited" {
		reason := valueOr(audit.NotAuditedDetail, valueOr(audit.NotAuditedReason, "no reason given"))
		return "Not audited: " + reason + "\nThis is not a clean result; the screen's accessibility tree could not support the rules."
	}
	if len(audit.Findings) == 0 {
		return fmt.Sprintf("Audited: no accessibility findings on this screen (%s).", countNoun(nodes, "tree node", "tree nodes"))
	}
	lines := []string{describeDeviceAccessibilityFindingCounts(audit, nodes)}
	unit := deviceAccessibilityUnit(audit.Platform)
	touchTargets := false
	for _, finding := range audit.Findings {
		touchTargets = touchTargets || finding.Category == "target_size"
		element := "unlabelled " + strings.ToLower(valueOr(finding.Element.Type, "element"))
		if finding.Element.Label != nil {
			element = fmt.Sprintf("%q", *finding.Element.Label)
		}
		line := fmt.Sprintf("  %-8s %-28s %s", finding.Severity, finding.Rule, element)
		if frame := finding.Element.VisualFrame; frame != nil {
			line += fmt.Sprintf(" at (%g, %g) %gx%g %s", frame.X, frame.Y, frame.W, frame.H, unit)
		}
		if frame := finding.Element.TouchFrame; frame != nil {
			line += fmt.Sprintf(", touch area %gx%g %s", frame.W, frame.H, unit)
		}
		if measured := describeDeviceAccessibilityMeasurements(finding.Measured, unit); measured != "" {
			line += ", " + measured
		}
		if len(finding.WCAG) > 0 {
			line += ", WCAG " + strings.Join(finding.WCAG, ", ")
		}
		if reason := finding.SeverityReason; reason != nil {
			line += ", " + describeDeviceAccessibilitySeverityReason(*reason, finding.Measured, unit)
		}
		lines = append(lines, line)
	}
	if audit.OmittedFindingCount > 0 {
		lines = append(lines, fmt.Sprintf("  %s not listed.", countNoun(audit.OmittedFindingCount, "more finding is", "more findings are")))
	}
	for _, skipped := range audit.SkippedRules {
		lines = append(lines, fmt.Sprintf("Skipped %s: %s.", skipped.Rule, strings.ReplaceAll(skipped.Reason, "_", " ")))
	}
	if touchTargets {
		lines = append(lines, "Touch target sizes are accessibility frames, which can be smaller than the area that responds to touch.")
	}
	return strings.Join(lines, "\n")
}

func describeDeviceAccessibilityFindingCounts(audit api.DeviceAccessibilityAudit, nodes int) string {
	bestPractice := 0
	for _, finding := range audit.Findings {
		if finding.Level == "best-practice" {
			bestPractice++
		}
	}
	counts := countNoun(len(audit.Findings)-bestPractice, "accessibility finding", "accessibility findings")
	if bestPractice > 0 {
		counts += ", plus " + countNoun(bestPractice, "best-practice finding", "best-practice findings")
	}
	return fmt.Sprintf("Audited: %s (%s).", counts, countNoun(nodes, "tree node", "tree nodes"))
}

func roundToTenth(value float64) float64 {
	return math.Round(value*10) / 10
}

func countNoun(count int, singular string, plural string) string {
	if count == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %s", count, plural)
}

func deviceAccessibilityUnit(platform string) string {
	switch platform {
	case "android":
		return "dp"
	case "web":
		return "px"
	}
	return "pt"
}

func describeDeviceAccessibilityMeasurements(measured []api.DeviceAccessibilityMeasurement, unit string) string {
	for _, measurement := range measured {
		switch measurement.Metric {
		case "contrast_ratio":
			return fmt.Sprintf("contrast %.2f:1, needs %g:1", measurement.Measured, measurement.Required)
		case "target_width", "target_height":
			return fmt.Sprintf("needs %gx%g %s", measurement.Required, measurement.Required, unit)
		}
	}
	return ""
}

func describeDeviceAccessibilitySeverityReason(reason api.DeviceAccessibilitySeverityReason, measured []api.DeviceAccessibilityMeasurement, unit string) string {
	switch reason.Code {
	case "touch_area_unconfirmed":
		return "lowered from serious: touch area unconfirmed"
	case "contrast_unbounded":
		return "lowered from serious: contrast ratio or text size unconfirmed"
	}
	diameter := reason.SpacingDiameterPt
	spacingCode := reason.Code == "spacing_exception" || reason.Code == "spacing_failed"
	if !spacingCode || diameter == nil || reason.NearbyTargetCount == nil {
		return "severity reason: " + strings.ReplaceAll(reason.Code, "_", " ")
	}
	if reason.Code == "spacing_failed" {
		return describeDeviceAccessibilitySpacingFailure(reason, *diameter, unit)
	}
	shownDiameter := roundToTenth(*diameter)
	explanation := fmt.Sprintf("passes the configured %g %s spacing", shownDiameter, unit)
	if len(reason.PassedWCAG) > 0 {
		explanation = fmt.Sprintf("passes WCAG %s by spacing", strings.Join(reason.PassedWCAG, ", "))
	}
	var distances []string
	if edge := reason.NearestTargetEdgeDistancePt; *reason.NearbyTargetCount > 0 && edge != nil {
		distances = append(distances, fmt.Sprintf("nearest target %g %s from center, needs %g", *edge, unit, roundToTenth(*diameter/2)))
	}
	if center := reason.NearestSmallTargetCenterDistancePt; center != nil {
		distances = append(distances, fmt.Sprintf("nearest small target %g %s, needs %g", *center, unit, shownDiameter))
	}
	if len(distances) == 0 {
		explanation += fmt.Sprintf(" (nothing within %g %s)", shownDiameter, unit)
	} else {
		explanation += " (" + strings.Join(distances, "; ") + ")"
	}
	for _, measurement := range measured {
		if measurement.Metric == "target_width" || measurement.Metric == "target_height" {
			return explanation + fmt.Sprintf("; %g %s is best practice", measurement.Required, unit)
		}
	}
	return explanation
}

func describeDeviceAccessibilitySpacingFailure(reason api.DeviceAccessibilitySeverityReason, diameter float64, unit string) string {
	shownDiameter := roundToTenth(diameter)
	explanation := "fails spacing"
	if shownDiameter < 24 {
		explanation = fmt.Sprintf("fails the configured %g %s spacing", shownDiameter, unit)
	}
	var measuredParts, failedParts []string
	if edge := reason.NearestTargetEdgeDistancePt; *reason.NearbyTargetCount > 0 && edge != nil {
		part := fmt.Sprintf("nearest target %g %s from center, needs %g", *edge, unit, roundToTenth(diameter/2))
		measuredParts = append(measuredParts, part)
		if *edge < diameter/2 {
			failedParts = append(failedParts, part)
		}
	}
	if center := reason.NearestSmallTargetCenterDistancePt; center != nil {
		part := fmt.Sprintf("nearest small target %g %s, needs %g", *center, unit, shownDiameter)
		measuredParts = append(measuredParts, part)
		if *center < diameter {
			failedParts = append(failedParts, part)
		}
	}
	if len(failedParts) == 0 {
		failedParts = measuredParts
	}
	if len(failedParts) == 0 {
		return explanation
	}
	return explanation + " (" + strings.Join(failedParts, "; ") + ")"
}

func valueOr(value *string, fallback string) string {
	if value == nil || *value == "" {
		return fallback
	}
	return *value
}

func explainDeviceAuditWorkerError(err error) error {
	var workerErr *devicesession.WorkerHTTPError
	if !errors.As(err, &workerErr) {
		return err
	}
	switch {
	case workerErr.StatusCode == http.StatusNotFound && workerHasNoAuditRoute(workerErr) &&
		analytics.FailureClassForError(err) != analytics.FailureClassSessionEnded:
		return errors.New("this session's device worker predates the accessibility audit; start a new session to run it")
	case workerErr.StatusCode == http.StatusNotImplemented:
		return errors.New("this device cannot run the accessibility audit; physical devices have none")
	}
	return err
}

func workerHasNoAuditRoute(workerErr *devicesession.WorkerHTTPError) bool {
	var answer struct {
		Detail string `json:"detail"`
	}
	return json.Unmarshal([]byte(workerErr.Body), &answer) == nil && answer.Detail == "Not Found"
}

func init() {
	deviceAuditCmd.Flags().Bool("a11y", false, "Run the accessibility audit (required)")
	deviceAuditCmd.Flags().Float64("min-target-size", defaultMinTargetSizePt, "Touch targets smaller than this many points (dp on Android) fail, unless WCAG's spacing exception applies")
	deviceAuditCmd.Flags().Float64("warn-target-size", 0, "Touch targets smaller than this many points (dp on Android) are a minor best-practice warning outside WCAG (default: the device's, 44 pt on iOS, 48 dp on Android); 0 turns it off")
	deviceAuditCmd.Flags().Bool("json", false, "Output as JSON")
	registerSessionTargetFlags(deviceAuditCmd)
	deviceCmd.AddCommand(deviceAuditCmd)
}
