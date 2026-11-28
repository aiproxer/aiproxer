//go:build !unix

package main

import "syscall"

func detachedProcessGroupAttr() (*syscall.SysProcAttr, bool) {
	return nil, false
}
