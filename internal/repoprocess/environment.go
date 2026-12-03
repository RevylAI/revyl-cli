// Package repoprocess prepares the environment of child processes that run a
// repository's own code, such as build and dev recipes, before-session
// scripts, Expo and Metro, and tooling that evaluates project files.
package repoprocess

import "strings"

const revylAPIKeyVariable = "REVYL_API_KEY"

// Environment returns env without REVYL_API_KEY, so code from the repository
// cannot read the person's Revyl API key. Names match case-insensitively
// because Windows environment names do.
func Environment(env []string) []string {
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(name, revylAPIKeyVariable) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}
