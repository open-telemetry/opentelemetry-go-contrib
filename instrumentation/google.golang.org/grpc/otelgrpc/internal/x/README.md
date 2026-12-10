# Feature Gates

The `otelgrpc` package contains feature gates used to enable opt-in attributes
of the [gRPC semantic conventions].

These feature gates are experimental and may change or be removed in backwards
incompatible ways.

## Features

- [Include Opt-In Metric Attributes](#include-opt-in-metric-attributes)

### Include Opt-In Metric Attributes

To record [opt-in attributes] on `rpc.server.call.duration`, list their names
comma-separated:

```console
export OTEL_GO_X_RPC_METRICS_OPTIN=server.address,server.port
```

The supported attributes are:

- `server.address`, recorded on `rpc.server.call.duration` by
  `NewServerHandler` from the host component of the HTTP/2 `:authority` header.
- `server.port`, recorded on `rpc.server.call.duration` by `NewServerHandler`
  from the port component of the HTTP/2 `:authority` header when a valid port
  (1-65535) is present.

Because these values come from client-supplied request headers, untrusted
clients can increase metric cardinality when enabled.

Unknown names are ignored.

[opt-in attributes]: https://github.com/open-telemetry/semantic-conventions/blob/main/docs/general/attribute-requirement-level.md#opt-in
[gRPC semantic conventions]: https://github.com/open-telemetry/semantic-conventions/blob/main/docs/rpc/grpc.md#metric-rpcservercallduration-grpc
