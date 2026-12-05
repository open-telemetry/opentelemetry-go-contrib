// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"math/rand/v2"
)

func rolldice(rolls int) []int {
	results := make([]int, rolls)
	for i := range rolls {
		results[i] = rollOnce()
	}
	return results
}

func simulateFailure() error {
	return errors.New("simulated server failure")
}

// rollOnce returns a random number between 1 and 6.
func rollOnce() int {
	roll := 1 + rand.IntN(6) //nolint:gosec // G404: Use of weak random number generator (math/rand instead of crypto/rand) is ignored as this is not security-sensitive.
	return roll
}
