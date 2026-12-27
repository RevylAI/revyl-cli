//go:build windows

package main

// belongsToAnotherUser is false on Windows, where new files take the access
// rules of their directory.
func belongsToAnotherUser(string) (bool, error) { return false, nil }
