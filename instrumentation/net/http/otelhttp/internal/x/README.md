# Feature Gates

The otelhttp package contains feature gates used to enable opt-in metrics and
metric attributes of the [HTTP metrics semantic conventions].

These opt-in metrics and feature gates are experimental and may change in
backwards incompatible ways as feedback is applied.

## Features

- [Include Opt-In Metrics](#include-opt-in-metrics)
- [Include Opt-In Metric Attributes](#include-opt-in-metric-attributes)

### Include Opt-In Metrics

To produce the [opt-in metrics] of the HTTP metrics conventions, list them
comma-separated:

```console
export OTEL_GO_X_HTTP_METRICS_OPTIN=http.client.active_requests,http.client.request.body.size,http.client.connection.duration,http.server.request.body.size,http.server.response.body.size
```

The supported metrics are:

- `http.client.active_requests`, produced by `Transport`. A request is counted
  from the start of `RoundTrip` until the underlying `RoundTripper` returns.
- `http.client.request.body.size`, produced by `Transport`.
- `http.client.connection.duration`, produced by `Transport`. It is recorded
  once for each connection that was dialed successfully, from the start to the
  end of the network connect (the TLS handshake is not included). Failed dials
  are not recorded. It relies on `httptrace.ClientTrace` hooks, so it only
  sees connections made by an `http.Transport`, or by a base `RoundTripper`
  that honors client traces.
- `http.server.request.body.size` and `http.server.response.body.size`, produced by `Handler` and `Middleware`.

`http.client.open_connections` is not supported. `net/http` has no hook that
reports when a connection is closed, so a gauge built from the available hooks
would drift upwards over time.

The body-size metrics are disabled by default and can be enabled independently.

Unknown names are ignored. Once the metrics API supports the opt-in metric
advisory parameter, this environment variable will be replaced by it.

### Include Opt-In Metric Attributes

To record [opt-in metric attributes] of the HTTP metrics conventions, list them
comma-separated:

```console
export OTEL_GO_X_HTTP_METRIC_ATTRIBUTES_OPTIN=url.scheme
```

The supported attributes are:

- `url.scheme`, recorded by `Transport` on `http.client.request.duration`,
  `http.client.request.body.size`, and `http.client.active_requests`.

Unknown names are ignored.

[opt-in metrics]: https://github.com/open-telemetry/semantic-conventions/blob/main/docs/general/metric-requirement-level.md#opt-in
[opt-in metric attributes]: https://github.com/open-telemetry/semantic-conventions/blob/main/docs/general/attribute-requirement-level.md#opt-in
[HTTP metrics semantic conventions]: https://github.com/open-telemetry/semantic-conventions/blob/main/docs/http/http-metrics.md
