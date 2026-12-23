package main

import (
	"path/filepath"
	"runtime"
	"testing"
)

func TestCommittedSkillsAreCurrent(t *testing.T) {
	_, filename, _, _ := runtime.Caller(0)
	if err := syncSkills(filepath.Join(filepath.Dir(filename), "..", ".."), true, false, false); err != nil {
		t.Fatal(err)
	}
}
