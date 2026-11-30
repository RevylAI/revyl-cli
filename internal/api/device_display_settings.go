package api

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

var iosFontSizeCodes = []string{"xs", "s", "m", "l", "xl", "xxl", "xxxl", "ax-m", "ax-l", "ax-xl", "ax-xxl", "ax-xxxl"}

type DeviceSetFontSizeRequest struct {
	Scale string `json:"scale"`
}

type DeviceSetAppearanceRequest struct {
	Appearance string `json:"appearance"`
}

func ParseDeviceAppearance(value string) (string, error) {
	appearance := strings.ToLower(strings.TrimSpace(value))
	if !ExecutionModeConfigInitialAppearance(appearance).Valid() {
		return "", fmt.Errorf("appearance must be 'light' or 'dark'; got %q", strings.TrimSpace(value))
	}
	return appearance, nil
}

// ParseDeviceFontSize checks a text size against what the platform accepts.
// An empty platform checks only that the value is a scale or a content size code.
func ParseDeviceFontSize(value, platform string) (string, error) {
	fontSize := strings.TrimSpace(value)
	if code := strings.ToLower(fontSize); slices.Contains(iosFontSizeCodes, code) {
		if strings.EqualFold(strings.TrimSpace(platform), "android") {
			return "", fmt.Errorf("font size %q is an iOS content size code, which Android does not accept; pass a scale from 0.5 to 2.0 instead, for example 2.0 for 200%%", code)
		}
		return code, nil
	}
	scale, err := strconv.ParseFloat(fontSize, 64)
	if err != nil || math.IsNaN(scale) || scale < 0.5 || scale > 2.0 {
		return "", fmt.Errorf("font size must be an Android scale from 0.5 to 2.0 (1.0 is the default, 2.0 is 200%%) or an iOS content size code (%s); got %q", strings.Join(iosFontSizeCodes, ", "), fontSize)
	}
	if strings.EqualFold(strings.TrimSpace(platform), "ios") {
		return "", fmt.Errorf("font size %q is a scale, which iOS does not apply as a percentage; pass a content size code instead, ax-xxxl for the largest or l for the default", fontSize)
	}
	return fontSize, nil
}
