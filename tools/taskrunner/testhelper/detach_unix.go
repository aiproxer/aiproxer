//go:build unix

package main

import "syscall"

func detachedProcessGroupAttr() (*syscall.SysProcAttr, bool) {
	return &syscall.SysProcAttr{Setpgid: true}, true
}
