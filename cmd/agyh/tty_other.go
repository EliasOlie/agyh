//go:build !unix

package main

func ttyForeground(_ int) bool { return true }
