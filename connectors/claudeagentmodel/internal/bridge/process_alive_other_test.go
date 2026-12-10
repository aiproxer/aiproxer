//go:build !linux

package bridge

// The descendant proofs skip on non-linux hosts before reaching these
// helpers (startDescendantProcess), so they only need to build there:
// killPID is a no-op and pidAlive conservatively reports alive.

func killPID(int) {}

func pidAlive(int) bool { return true }
