// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package host

import (
	"testing"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/stretchr/testify/assert"
)

func TestOtherCPUTime(t *testing.T) {
	times := cpu.TimesStat{
		User:    600,
		System:  50,
		Idle:    300,
		Nice:    10,
		Iowait:  10,
		Irq:     10,
		Softirq: 10,
		Steal:   10,
	}
	assert.InDelta(t, 50, otherCPUTime(times), 0, "without guest time")

	// Linux includes guest time in User and guest_nice time in Nice.
	times.Guest = 500
	times.GuestNice = 5
	assert.InDelta(t, 50, otherCPUTime(times), 0, "with guest time")
}
