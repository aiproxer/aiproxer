//go:build !windows

package main

// restrictAdmin reports whether the child needs a restricted token. The
// snapshot launcher only runs on Windows (where GitHub-hosted runners start
// steps elevated); elsewhere there is no admin token to drop.
func restrictAdmin() (bool, error) {
	return false, nil
}
