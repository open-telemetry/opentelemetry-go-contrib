# Experimental Features

This package contains support for experimental features in `otelrestful`.
It should only be used for features defined in the OpenTelemetry specification.

## Opt-In Metrics

To enable opt-in HTTP server metrics, set the `OTEL_GO_X_HTTP_METRICS_OPTIN`
environment variable to a comma-separated list of metric names:

```sh
export OTEL_GO_X_HTTP_METRICS_OPTIN=http.server.request.body.size,http.server.response.body.size
```
