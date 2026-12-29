// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package detectors

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMatchAny(t *testing.T) {
	filter := matchAny([]*regexp.Regexp{regexp.MustCompile(`^Name$`), regexp.MustCompile(`^team-`)})
	assert.True(t, filter("Name"))
	assert.True(t, filter("team-a"))
	assert.False(t, filter("HostName"), "anchored pattern does not match a longer key")
	assert.False(t, filter("my-team-a"))

	unanchored := matchAny([]*regexp.Regexp{regexp.MustCompile(`Name`)})
	assert.True(t, unanchored("HostName"), "patterns are unanchored unless anchored explicitly")

	assert.False(t, matchAny(nil)("Name"))
}
