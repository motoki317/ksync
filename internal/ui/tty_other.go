//go:build !unix

package ui

import (
	"errors"
	"os"
)

// Without Unix nonblocking reads, only terminals that accept deadlines can drain queued input.
func drainTTY(*os.File) {}

// Without Unix polling, the picker checks cancellation between blocking reads.
func pollReader(int) (func([]byte) (int, error), func(), error) {
	return nil, nil, errors.New("non-blocking reads unsupported on this platform")
}
