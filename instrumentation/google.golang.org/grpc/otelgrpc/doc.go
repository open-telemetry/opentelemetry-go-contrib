// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

/*
Package otelgrpc is the instrumentation library for [google.golang.org/grpc].

Use [NewClientOptions] to instrument a gRPC client. Combine its options with
your own using append:

	opts := append(otelgrpc.NewClientOptions(), grpc.WithTransportCredentials(creds))
	conn, err := grpc.NewClient(target, opts...)

[NewClientOptions] records server.address and server.port from the dial
target, including for calls that fail before a connection is established.
[NewClientHandler] with [grpc.WithStatsHandler] also instruments a client, but
records the resolved peer address instead. Use one or the other, not both.

Use [NewServerHandler] with [grpc.StatsHandler] to instrument a gRPC server.
*/
package otelgrpc
