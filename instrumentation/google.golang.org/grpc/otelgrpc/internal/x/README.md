# Feature Gates

The `otelgrpc` package contains feature gates used to enable opt-in attributes
of the [RPC metrics semantic conventions].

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
  `NewServerHandler` from `stats.InHeader.LocalAddr`.
- `server.port`, recorded on `rpc.server.call.duration` by `NewServerHandler`
  from `stats.InHeader.LocalAddr` when a positive numeric port is present.

Unknown names are ignored.

[opt-in attributes]: https://github.com/open-telemetry/semantic-conventions/blob/main/docs/general/attribute-requirement-level.md#opt-in
[RPC metrics semantic conventions]: https://github.com/open-telemetry/semantic-conventions/blob/main/docs/rpc/rpc-metrics.md
