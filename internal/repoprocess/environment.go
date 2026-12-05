// Package repoprocess prepares the environment of child processes that run a
// repository's own code, such as build and dev recipes, before-session
// scripts, Expo and Metro, and tooling that evaluates project files.
package repoprocess

import (
	"strings"
	"sync"
)

const revylAPIKeyVariable = "REVYL_API_KEY"

var concealedValues struct {
	sync.Mutex
	values map[string]bool
}

// ConcealValue makes Environment leave out every variable that holds value,
// whatever its name, such as a Revyl credential this process resolved.
func ConcealValue(value string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	concealedValues.Lock()
	defer concealedValues.Unlock()
	if concealedValues.values == nil {
		concealedValues.values = map[string]bool{}
	}
	concealedValues.values[value] = true
}

// Environment returns env without REVYL_API_KEY and without any other
// variable that holds the same value or a value passed to ConcealValue, so
// code from the repository cannot read the person's Revyl credentials under
// another name. Names match case-insensitively because Windows environment
// names do.
func Environment(env []string) []string {
	concealed := map[string]bool{}
	for _, entry := range env {
		if name, value, _ := strings.Cut(entry, "="); strings.EqualFold(name, revylAPIKeyVariable) && strings.TrimSpace(value) != "" {
			concealed[strings.TrimSpace(value)] = true
		}
	}
	concealedValues.Lock()
	for value := range concealedValues.values {
		concealed[value] = true
	}
	concealedValues.Unlock()

	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		if strings.EqualFold(name, revylAPIKeyVariable) || concealed[strings.TrimSpace(value)] {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

// ConcealedValueRanges returns the byte range of every occurrence in text of
// a value passed to ConcealValue.
func ConcealedValueRanges(text string) [][2]int {
	concealedValues.Lock()
	defer concealedValues.Unlock()
	var ranges [][2]int
	for value := range concealedValues.values {
		for offset := 0; ; {
			index := strings.Index(text[offset:], value)
			if index < 0 {
				break
			}
			start := offset + index
			ranges = append(ranges, [2]int{start, start + len(value)})
			offset = start + 1
		}
	}
	return ranges
}

// RedactConcealedValues replaces every value passed to ConcealValue that
// appears in text, such as a credential a repository script printed.
func RedactConcealedValues(text string) string {
	concealedValues.Lock()
	defer concealedValues.Unlock()
	for value := range concealedValues.values {
		text = strings.ReplaceAll(text, value, "<redacted>")
	}
	return text
}
