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
export OTEL_GO_X_HTTP_METRICS_OPTIN=http.client.active_requests,http.client.open_connections,http.client.request.body.size,http.server.request.body.size,http.server.response.body.size
```

The supported metrics are:

- `http.client.active_requests`, produced by `Transport`. A request is counted
  from the start of `RoundTrip` until the underlying `RoundTripper` returns.
- `http.client.open_connections`, produced when `NewTransport` receives
  `WithConnectionTracking()` and the base is an `*http.Transport`. Omit this
  option for custom `http` or `https` handlers. Tracking clones the transport (creating
  a separate connection pool and initializing the base transport's lazy HTTP/2
  defaults on first call) and wraps `DialContext` (falling back to `Dial` when
  set) while leaving the original transport's hooks untouched. On the clone,
  successful ordinary dials (`DialContext` and legacy `Dial`) are wrapped in a
  tracked connection, while custom `DialTLS`/`DialTLSContext` connections and
  all callback and dial errors are returned unwrapped (and custom TLS
  connections remain uncounted). Context-taking callbacks
  (`DialContext`, `Proxy`, `GetProxyConnectHeader`, `OnProxyConnectResponse`,
  and `DialTLSContext`) isolate internal dial metadata and private traces from
  nested calls. When explicit `Protocols` enabling HTTP/2 or unencrypted HTTP/2
  coexists with a copied `TLSNextProto["h2"]` entry after `Clone`, connection
  tracking is skipped and the original transport is used unchanged. Non-HTTP(S)
  registered schemes are routed to the original transport without connection
  tracking while retaining request instrumentation when the request passes
  filters. Custom `http`/`https` overrides cannot be preserved across `Clone`.
  Unused successful direct `http://` dials with a `nil` `Proxy` count as `idle`
  when keep-alive is enabled. Transports with a `Proxy` callback (including
  `http.ProxyFromEnvironment`), `https://`, and proxied dials enter counting on
  `GotConn`. Filtered requests never capture target attributes and temporarily
  withdraw any already-counted idle socket they borrow. Only tracked clones
  expose `CloseIdleConnections` (for the owned clone), not disabled wrappers,
  non-`*http.Transport` bases, or fallback transports.
- `http.client.request.body.size`, produced by `Transport`.
- `http.server.request.body.size` and `http.server.response.body.size`, produced by `Handler` and `Middleware`.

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
  `http.client.request.body.size`, `http.client.active_requests`, and
  `http.client.open_connections`.

Unknown names are ignored.

[opt-in metrics]: https://github.com/open-telemetry/semantic-conventions/blob/main/docs/general/metric-requirement-level.md#opt-in
[opt-in metric attributes]: https://github.com/open-telemetry/semantic-conventions/blob/main/docs/general/attribute-requirement-level.md#opt-in
[HTTP metrics semantic conventions]: https://github.com/open-telemetry/semantic-conventions/blob/main/docs/http/http-metrics.md
