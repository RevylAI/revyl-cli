package main

import (
	"strings"
	"testing"
)

func TestCommandStartsRepositoryCodeOnlyForCommandsThatRunProjectCode(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{args: []string{"dev"}, want: true},
		{args: []string{"--dev", "dev", "--detach"}, want: true},
		{args: []string{"dev", "start", "--platform", "ios"}, want: true},
		{args: []string{"build", "--platform", "android"}, want: true},
		{args: []string{"init"}, want: true},
		{args: []string{"device", "start", "--platform", "ios"}, want: true},
		{args: []string{"test", "run", "login", "--build"}, want: true},
		{args: []string{"workflow", "run", "smoke", "--build=true"}, want: true},
		{args: []string{"device", "tap", "--target", "Sign in"}, want: false},
		{args: []string{"device", "stop"}, want: false},
		{args: []string{"auth", "status"}, want: false},
		{args: []string{"mcp", "serve"}, want: false},
		{args: []string{"dev", "status"}, want: false},
		{args: []string{"dev", "rebuild"}, want: false},
		{args: []string{"build", "list"}, want: false},
		{args: []string{"build", "upload"}, want: false},
		{args: []string{"test", "run", "login"}, want: false},
		{args: []string{"test", "run", "login", "--build", "--build=false"}, want: false},
		{args: []string{"test", "run", "login", "--", "--build"}, want: false},
		{args: []string{"not-a-command"}, want: false},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			if got := commandStartsRepositoryCode(tc.args); got != tc.want {
				t.Fatalf("commandStartsRepositoryCode(%q) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}
