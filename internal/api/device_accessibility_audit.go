package api

type DeviceAccessibilityAudit struct {
	Status                string                             `json:"status"`
	NotAuditedReason      *string                            `json:"not_audited_reason"`
	NotAuditedDetail      *string                            `json:"not_audited_detail"`
	Platform              string                             `json:"platform"`
	ScreenKey             *string                            `json:"screen_key"`
	ScreenName            *string                            `json:"screen_name"`
	Engine                DeviceAccessibilityEngine          `json:"engine"`
	NodeCount             *int                               `json:"node_count"`
	TreeCoverageRatio     *float64                           `json:"tree_coverage_ratio"`
	MinTreeCoverageRatio  *float64                           `json:"min_tree_coverage_ratio"`
	MeaningfulElements    *int                               `json:"meaningful_element_count"`
	CaptureMs             *int                               `json:"capture_ms"`
	EvaluateMs            *int                               `json:"evaluate_ms"`
	ScreenshotScaleFactor *float64                           `json:"screenshot_scale_factor"`
	OmittedFindingCount   int                                `json:"omitted_finding_count"`
	Findings              []DeviceAccessibilityFinding       `json:"findings"`
	SkippedRules          []DeviceAccessibilityAuditSkipped  `json:"skipped_rules"`
	HiddenFindings        *DeviceAccessibilityHiddenFindings `json:"hidden_findings"`
}

type DeviceAccessibilityHiddenFindings struct {
	OmittedCount int                                `json:"omitted_count"`
	Listed       []DeviceAccessibilityHiddenFinding `json:"listed"`
}

type DeviceAccessibilityHiddenFinding struct {
	Rule       string                        `json:"rule"`
	Severity   string                        `json:"severity"`
	ElementKey string                        `json:"element_key"`
	Label      *string                       `json:"label"`
	Visibility DeviceAccessibilityVisibility `json:"visibility"`
}

type DeviceAccessibilityEngine struct {
	Source  string `json:"source"`
	Version string `json:"version"`
}

type DeviceAccessibilityFinding struct {
	ID               string                             `json:"id"`
	Rule             string                             `json:"rule"`
	Category         string                             `json:"category"`
	WCAG             []string                           `json:"wcag"`
	Level            string                             `json:"level"`
	Severity         string                             `json:"severity"`
	PlatformSeverity *string                            `json:"platform_severity"`
	Element          DeviceAccessibilityAuditElement    `json:"element"`
	Measured         []DeviceAccessibilityMeasurement   `json:"measured"`
	Suggestion       *string                            `json:"suggestion"`
	HelpURL          *string                            `json:"help_url"`
	SeverityReason   *DeviceAccessibilitySeverityReason `json:"severity_reason"`
	Visibility       *DeviceAccessibilityVisibility     `json:"visibility"`
}

type DeviceAccessibilityVisibility struct {
	VisibleFraction *float64 `json:"visible_fraction"`
	Causes          []string `json:"causes"`
	CoveredBy       *string  `json:"covered_by"`
}

type DeviceAccessibilitySeverityReason struct {
	Code                               string   `json:"code"`
	PassedWCAG                         []string `json:"passed_wcag"`
	SpacingDiameterPt                  *float64 `json:"spacing_diameter_pt"`
	NearbyTargetCount                  *int     `json:"nearby_target_count"`
	NearestTargetEdgeDistancePt        *float64 `json:"nearest_target_edge_distance_pt"`
	NearestSmallTargetCenterDistancePt *float64 `json:"nearest_small_target_center_distance_pt"`
}

type DeviceAccessibilityAuditElement struct {
	Identifier    *string                   `json:"identifier"`
	HierarchyPath *string                   `json:"hierarchy_path"`
	Label         *string                   `json:"label"`
	Type          *string                   `json:"type"`
	VisualFrame   *DeviceAccessibilityFrame `json:"visual_frame"`
	TouchFrame    *DeviceAccessibilityFrame `json:"touch_frame"`
}

type DeviceAccessibilityFrame struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

type DeviceAccessibilityMeasurement struct {
	Metric   string  `json:"metric"`
	Measured float64 `json:"measured"`
	Required float64 `json:"required"`
}

type DeviceAccessibilityAuditSkipped struct {
	Rule   string `json:"rule"`
	Reason string `json:"reason"`
}
