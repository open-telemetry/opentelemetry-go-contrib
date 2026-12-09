// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Uninstrumented provides an example rolldice service that is not instrumented
// with observability.
package main

import (
	"context"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"
)

func main() {
	if err := run(); err != nil {
		log.Fatalln(err)
	}
}

func run() (err error) {
	// Handle SIGINT (CTRL+C) gracefully.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	// Start HTTP server.
	port := os.Getenv("APPLICATION_PORT")
	if port == "" {
		port = "8080"
	}

	srv := &http.Server{
		Addr:         ":" + port,
		BaseContext:  func(net.Listener) context.Context { return ctx },
		ReadTimeout:  time.Second,
		WriteTimeout: 10 * time.Second,
		Handler:      newHTTPHandler(),
	}
	srvErr := make(chan error, 1)
	go func() {
		log.Println("Running HTTP server...")
		srvErr <- srv.ListenAndServe()
	}()

	// Wait for interruption.
	select {
	case err = <-srvErr:
		// Error when starting HTTP server.
		return err
	case <-ctx.Done():
		// Wait for first CTRL+C.
		// Stop receiving signal notifications as soon as possible.
		stop()
	}

	// When Shutdown is called, ListenAndServe immediately returns ErrServerClosed.
	err = srv.Shutdown(context.Background())
	return err
}

func newHTTPHandler() http.Handler {
	mux := http.NewServeMux()

	// Register handlers.
	mux.HandleFunc("GET /rolldice", handleRolldice)
	mux.HandleFunc("POST /rolldice", handleRolldice)
	mux.HandleFunc("/rolldice", methodNotAllowed("GET, HEAD, POST"))
	mux.HandleFunc("GET /fail", handleFail)
	mux.HandleFunc("/fail", methodNotAllowed("GET, HEAD"))
	return mux
}

func methodNotAllowed(allow string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Allow", allow)
		writeClientError(w, http.StatusMethodNotAllowed, http.StatusText(http.StatusMethodNotAllowed))
	}
}

func handleRolldice(w http.ResponseWriter, r *http.Request) {
	rolls, valid := parseRolls(r.URL.RawQuery)
	if !valid {
		writeClientError(w, http.StatusBadRequest, "Parameter rolls must be an integer from 1 to 1000")
		return
	}

	results := rolldice(rolls)
	player := r.URL.Query().Get("player")
	if player == "" {
		log.Printf("DEBUG: anonymous player rolled %v", results)
	} else {
		log.Printf("DEBUG: player=%s rolled %v", strconv.Quote(player), results)
	}
	log.Printf("INFO: %s %s -> 200 OK", strconv.Quote(r.Method), strconv.Quote(r.URL.String()))

	if len(results) == 1 {
		writeJSON(w, http.StatusOK, results[0])
	} else {
		writeJSON(w, http.StatusOK, results)
	}
}

// Inspect the raw pairs so a malformed rolls value cannot be mistaken for an omitted count.
func parseRolls(rawQuery string) (int, bool) {
	var rawRolls string
	found := false
	for param := range strings.SplitSeq(rawQuery, "&") {
		rawKey, rawValue, _ := strings.Cut(param, "=")
		key, err := url.QueryUnescape(rawKey)
		if err != nil || key != "rolls" {
			continue
		}
		if found {
			return 0, false
		}
		rawRolls = rawValue
		found = true
	}
	if !found {
		return 1, true
	}

	value, err := url.QueryUnescape(rawRolls)
	if err != nil {
		return 0, false
	}
	rolls, err := strconv.ParseUint(value, 10, 16)
	return int(rolls), err == nil && rolls >= 1 && rolls <= 1000
}

func handleFail(w http.ResponseWriter, _ *http.Request) {
	err := simulateFailure()
	log.Printf("ERROR: %v", err)
	w.WriteHeader(http.StatusInternalServerError)
}

func writeClientError(w http.ResponseWriter, status int, message string) {
	log.Printf("WARN: %s", message)
	writeJSON(w, status, map[string]string{
		"status":  "error",
		"message": message,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		log.Printf("ERROR: %v", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
