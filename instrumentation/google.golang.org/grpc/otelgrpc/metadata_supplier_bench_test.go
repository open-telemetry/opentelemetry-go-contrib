// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelgrpc

import (
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/metadata"
)

func BenchmarkMetadataSupplier(b *testing.B) {
	ctx := b.Context()
	propagator := otel.GetTextMapPropagator()

	b.Run("extract", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = extract(ctx, propagator)
		}
	})

	b.Run("inject", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = inject(ctx, propagator)
		}
	})

	// The cases below use a typical server-side incoming metadata and a client
	// context that already carries outgoing metadata.
	tc := propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{})

	incoming := metadata.NewIncomingContext(ctx, metadata.Pairs(
		":authority", "localhost:50051",
		"content-type", "application/grpc",
		"user-agent", "grpc-go/1.85.0",
		"grpc-accept-encoding", "gzip",
		"grpc-timeout", "4999924u",
		"x-request-id", "abc123",
		"traceparent", "00-0102030405060708090a0b0c0d0e0f10-0102030405060708-01",
		"tracestate", "vendor=value",
	))
	b.Run("extract_with_metadata", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = extract(incoming, tc)
		}
	})

	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{0x01},
		SpanID:     trace.SpanID{0x01},
		TraceFlags: trace.FlagsSampled,
	})
	outgoing := trace.ContextWithSpanContext(ctx, sc)
	outgoing = metadata.AppendToOutgoingContext(outgoing,
		"x-request-id", "abc123",
		"x-forwarded-for", "10.0.0.1",
	)
	b.Run("inject_with_metadata", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = inject(outgoing, tc)
		}
	})

	// A propagator overwriting a key already present in the outgoing metadata.
	existing := metadata.AppendToOutgoingContext(outgoing,
		"traceparent", "00-ffffffffffffffffffffffffffffffff-ffffffffffffffff-01",
	)
	b.Run("inject_replace", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = inject(existing, tc)
		}
	})
}
