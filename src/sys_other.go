//go:build !linux

package main

import "errors"

// The mirror runs on Linux (or Linux inside WSL); this only lets the tests build elsewhere.
func lockLoad() (func(), error) { return nil, errors.New("the mirror runs on Linux only") }
func freeBytes(string) uint64     { return 0 }
