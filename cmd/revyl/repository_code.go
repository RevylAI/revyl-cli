package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/revyl/cli/internal/auth"
	"github.com/revyl/cli/internal/tui"
)

// concealAPIKeyBeforeRepositoryCode moves REVYL_API_KEY out of this process's
// starting environment when the command args name can run code from the
// project it works in. That code runs as the same user and could read the key
// there. When the move fails, the command must not run.
func concealAPIKeyBeforeRepositoryCode(args []string) error {
	if !commandStartsRepositoryCode(args) {
		return nil
	}
	if err := auth.ConcealEnvironmentAPIKey(); err != nil {
		return fmt.Errorf("this command runs your project's own code, so Revyl moves REVYL_API_KEY out of its environment first, and that failed (%v). Save the key with `revyl auth persist-cloud-env` or sign in with `revyl auth login`, then run the command again without REVYL_API_KEY set", err)
	}
	return nil
}

func commandStartsRepositoryCode(args []string) bool {
	command, remaining, err := rootCmd.Find(args)
	if err != nil {
		return false
	}
	startsRepositoryCode := repositoryCodeRule(command)
	return startsRepositoryCode != nil && startsRepositoryCode(remaining)
}

// repositoryCodeRule returns, for a command that can run project code (build
// and dev recipes, before-session scripts, Expo and Metro dev servers,
// xcodebuild and EAS, or the TUI hub that launches them), whether its
// remaining arguments make it do so. Every other command gets nil.
func repositoryCodeRule(command *cobra.Command) func(remaining []string) bool {
	switch command {
	case rootCmd:
		return func([]string) bool { return tui.ShouldRunTUI(false, false) }
	case devCmd, devStartCmd, buildCmd, initCmd, mcpServeCmd, deviceStartCmd:
		return func([]string) bool { return true }
	case testRunCmd, workflowRunCmd:
		return requestsBuild
	}
	return nil
}

func requestsBuild(args []string) bool {
	build := false
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "--build" {
			build = true
		}
		if value, found := strings.CutPrefix(arg, "--build="); found {
			build, _ = strconv.ParseBool(value)
		}
	}
	return build
}
