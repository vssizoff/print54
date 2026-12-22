//go:build !windows

package main

func maybeRunAsWindowsService() bool { return false }
