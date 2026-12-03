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

type DeviceSetOrientationRequest struct {
	Orientation string `json:"orientation"`
}

// DeviceOrientations are the orientations a running device can rotate to.
// Only Android rotates to the last three.
var DeviceOrientations = []string{"portrait", "landscape", "landscape_left", "landscape_right", "upside_down"}

// DeviceAccessibilitySettingsRequest names the accessibility settings to change
// on a running simulator or emulator; nil and empty fields stay as they are.
type DeviceAccessibilitySettingsRequest struct {
	BoldText         *bool  `json:"bold_text,omitempty"`
	ReduceMotion     *bool  `json:"reduce_motion,omitempty"`
	DisplaySize      string `json:"display_size,omitempty"`
	IncreaseContrast *bool  `json:"increase_contrast,omitempty"`
}

// DeviceAccessibilitySettings is what a running simulator or emulator reports;
// a setting its platform does not have is null.
type DeviceAccessibilitySettings struct {
	FontSize          string  `json:"font_size"`
	Appearance        string  `json:"appearance"`
	BoldText          *bool   `json:"bold_text"`
	ReduceMotion      *bool   `json:"reduce_motion"`
	DisplaySize       *string `json:"display_size"`
	DisplayDensityDPI *int    `json:"display_density_dpi"`
	IncreaseContrast  bool    `json:"increase_contrast"`
}

func ParseDeviceDisplaySize(value string) (string, error) {
	displaySize := strings.ToLower(strings.TrimSpace(value))
	if !ExecutionModeConfigInitialDisplaySize(displaySize).Valid() {
		return "", fmt.Errorf("display size must be small, default, large or largest; got %q", strings.TrimSpace(value))
	}
	return displaySize, nil
}

// CheckDeviceAccessibilitySettingsPlatform refuses accessibility settings the
// platform cannot apply. An empty platform refuses nothing.
func CheckDeviceAccessibilitySettingsPlatform(platform string, boldText, reduceMotion bool, displaySize string) error {
	if !strings.EqualFold(strings.TrimSpace(platform), "ios") {
		return nil
	}
	switch {
	case boldText:
		return fmt.Errorf("bold text is not available on an iOS simulator, which has no simctl option for it; it works on Android 12 (API 31) or later")
	case reduceMotion:
		return fmt.Errorf("reduce motion is not available on an iOS simulator, which has no simctl option for it; it works on Android")
	case strings.TrimSpace(displaySize) != "":
		return fmt.Errorf("display size is an Android setting; iOS has no display size")
	}
	return nil
}

func ParseDeviceAppearance(value string) (string, error) {
	appearance := strings.ToLower(strings.TrimSpace(value))
	if !ExecutionModeConfigInitialAppearance(appearance).Valid() {
		return "", fmt.Errorf("appearance must be 'light' or 'dark'; got %q", strings.TrimSpace(value))
	}
	return appearance, nil
}

// ParseDeviceOrientation checks an orientation against what the platform can
// rotate to. An empty platform checks only that the value is an orientation.
func ParseDeviceOrientation(value, platform string) (string, error) {
	orientation := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(value)), "-", "_")
	if !slices.Contains(DeviceOrientations, orientation) {
		return "", fmt.Errorf("orientation must be %s; got %q", strings.Join(DeviceOrientations, ", "), strings.TrimSpace(value))
	}
	if orientation != "portrait" && orientation != "landscape" && strings.EqualFold(strings.TrimSpace(platform), "ios") {
		return "", fmt.Errorf("orientation %q is available only on Android; an iOS device rotates to portrait or landscape", orientation)
	}
	return orientation, nil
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
		return "", fmt.Errorf("font size %q is a scale, which iOS does not apply as a percentage; pass a content size code instead: no code is exactly 200%%, ax-l puts body text at about 194%% of the default and ax-xl at about 235%%, ax-xxxl is the largest and l the default", fontSize)
	}
	return fontSize, nil
}
