package devicesession

import (
	"fmt"
	"os"
	"regexp"
)

var webSecretNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

func ResolveDeviceTypeText(text, textEnv string) (string, error) {
	if textEnv == "" {
		if text == "" {
			return "", fmt.Errorf("text is required -- provide text or text_env")
		}
		return text, nil
	}
	if text != "" {
		return "", fmt.Errorf("text and text_env are mutually exclusive")
	}
	if !webSecretNamePattern.MatchString(textEnv) {
		return "", fmt.Errorf("text_env must be an environment variable name matching [A-Za-z_][A-Za-z0-9_]*, at most 128 characters")
	}
	value, present := os.LookupEnv(textEnv)
	if !present || value == "" {
		return "", fmt.Errorf("text_env must name a non-empty local environment variable")
	}
	return value, nil
}
