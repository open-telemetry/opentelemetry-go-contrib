// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHandleRolldiceInvalidRolls(t *testing.T) {
	for _, test := range []struct {
		name    string
		rolls   string
		status  int
		message string
	}{
		{name: "malformed", rolls: "invalid", status: http.StatusBadRequest, message: "Parameter rolls must be a positive integer"},
		{name: "empty", rolls: "", status: http.StatusBadRequest, message: "Parameter rolls must be a positive integer"},
		{name: "zero", rolls: "0", status: http.StatusInternalServerError},
		{name: "negative", rolls: "-1", status: http.StatusInternalServerError},
		{name: "over limit", rolls: "1001", status: http.StatusBadRequest, message: "rolls parameter exceeds maximum allowed value"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/rolldice?rolls="+test.rolls, nil)
			response := httptest.NewRecorder()

			handleRolldice(response, request)

			if response.Code != test.status {
				t.Fatalf("status = %d, want %d", response.Code, test.status)
			}
			if test.message == "" {
				if response.Body.Len() != 0 {
					t.Errorf("body = %q, want an empty response", response.Body.String())
				}
				return
			}
			if got := response.Header().Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}
			var body map[string]string
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode error response: %v", err)
			}
			if body["status"] != "error" || body["message"] != test.message {
				t.Errorf("body = %v, want error with message %q", body, test.message)
			}
		})
	}
}
