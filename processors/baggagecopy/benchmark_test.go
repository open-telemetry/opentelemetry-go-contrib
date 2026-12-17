// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package baggagecopy

import (
	"context"
	"fmt"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/sdk/trace"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// benchSpanAttributes are the attributes an HTTP server span is started with,
// used to give the benchmarked span a realistic attribute count. url.path is
// also a baggage key in benchBaggage, so the collision is exercised for every
// attribute count but zero.
var benchSpanAttributes = []attribute.KeyValue{
	attribute.String("http.request.method", "GET"),
	attribute.String("url.path", "/admin/delete"),
	attribute.String("url.scheme", "https"),
	attribute.String("url.full", "https://example.com/admin/delete"),
	attribute.String("server.address", "example.com"),
	attribute.Int("server.port", 443),
	attribute.String("network.protocol.name", "http"),
	attribute.String("network.protocol.version", "1.1"),
	attribute.String("network.peer.address", "203.0.113.7"),
	attribute.Int("network.peer.port", 4444),
	attribute.String("client.address", "203.0.113.7"),
	attribute.String("user_agent.original", "curl/8.7.1"),
	attribute.String("http.route", "/admin/:action"),
	attribute.String("service.name", "frontend"),
	attribute.String("deployment.environment.name", "production"),
	attribute.String("host.name", "frontend-7d9f5c8f4b-h2xkq"),
	attribute.String("k8s.pod.name", "frontend-7d9f5c8f4b-h2xkq"),
	attribute.String("k8s.namespace.name", "shop"),
	attribute.String("cloud.region", "eu-west-1"),
	attribute.String("telemetry.sdk.language", "go"),
}

// benchBaggage are the baggage members propagated to the benchmarked span.
var benchBaggage = [][2]string{
	{"enduser.id", "alice"},
	{"tenant.id", "acme"},
	{"session.id", "4f6d1c0a"},
	{"url.path", "/healthz"},
}

// BenchmarkSpanProcessorOnStart measures [WithOverwrite] false, which reads the
// attributes of the span, against the default, which does not. Compare the two
// with benchstat -col /Overwrite.
//
// A span is started per iteration because OnStart mutates it, so the cost of
// starting one is included in both.
func BenchmarkSpanProcessorOnStart(b *testing.B) {
	processors := []struct {
		overwrite bool
		proc      *SpanProcessor
	}{
		{true, NewSpanProcessor(AllowAllMembers)},
		{false, NewSpanProcessor(AllowAllMembers, WithOverwrite(false))},
	}

	ctx := benchBaggageContext(b)
	// The provider holds no span processor, so OnStart is only called below.
	tracer := trace.NewTracerProvider().Tracer("benchmark")

	for _, p := range processors {
		for _, n := range []int{0, 5, 10, 20} {
			name := fmt.Sprintf("Overwrite=%t/Attributes=%d", p.overwrite, n)
			b.Run(name, func(b *testing.B) {
				start := oteltrace.WithAttributes(benchSpanAttributes[:n]...)
				startCtx := b.Context()

				b.ReportAllocs()
				for b.Loop() {
					_, span := tracer.Start(startCtx, "benchmark", start)
					p.proc.OnStart(ctx, span.(trace.ReadWriteSpan))
					span.End()
				}
			})
		}
	}
}

func benchBaggageContext(b *testing.B) context.Context {
	b.Helper()

	bag, err := baggage.New()
	if err != nil {
		b.Fatal(err)
	}
	for _, kv := range benchBaggage {
		m, err := baggage.NewMemberRaw(kv[0], kv[1])
		if err != nil {
			b.Fatal(err)
		}
		if bag, err = bag.SetMember(m); err != nil {
			b.Fatal(err)
		}
	}
	return baggage.ContextWithBaggage(b.Context(), bag)
}
