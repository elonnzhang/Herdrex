//go:build !darwin && !linux

package util

import "errors"

// ForegroundGroup reads no process here: herdrex reads processes in-process
// only on macOS and Linux.
func ForegroundGroup(int) (int, error) { return 0, errors.ErrUnsupported }

// GroupLeader reads no process here, as ForegroundGroup.
func GroupLeader(int) (Process, error) { return Process{}, errors.ErrUnsupported }

// Identify reads no process here, as ForegroundGroup.
func Identify(int) (ProcessID, error) { return ProcessID{}, errors.ErrUnsupported }

// Describe reads no process here, as ForegroundGroup.
func Describe(int) (ProcessInfo, error) { return ProcessInfo{}, errors.ErrUnsupported }
