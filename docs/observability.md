# HTTP observability

Create one `telemetry.Registry` at service startup. Call `RecordRequest` once
per completed response with the service role, application operation, status
code, and elapsed duration. Call `RecordAuthRejection` with the role and
application error code when the authentication or authorization boundary
rejects a request.

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `ato_auth_rejections_total` | Counter | `code`, `role` | Authentication and authorization rejections by application error code, such as `AUTH_REQUIRED` or `FORBIDDEN`. |
| `ato_http_request_duration_seconds` | Histogram | `operation`, `role` | HTTP response latency in seconds. Exposes cumulative `_bucket` samples with the `le` label, plus `_sum` and `_count`. |
| `ato_http_requests_total` | Counter | `operation`, `role`, `status_class` | Completed HTTP requests by response class, from `1xx` through `5xx`. Codes outside 100–599 use `other`. |
| `ato_process_uptime_seconds` | Gauge | | Seconds since the registry was initialized. |

Metric families and label names are emitted in deterministic lexical order,
while histogram buckets preserve numeric `le` ordering. The histogram uses
inclusive bounds of 0.005, 0.01, 0.025, 0.05, 0.1, 0.25,
0.5, 1, 2.5, 5, and 10 seconds, plus the `+Inf` bucket. Metrics reset when
the registry is recreated.

Use service role names such as `standalone`, `cluster`, and `node` and
application operation names such as `list`. Metric labels accept ASCII letters,
digits, underscores, and hyphens for up to 64 bytes, starting with a letter or
digit. Empty or invalid labels become `other`. The HTTP metrics share a
128-pair budget for `role` and `operation`. The rejection counter has its own
128-pair budget for `role` and `code`. Each budget reserves one pair with both
values set to `other`. New pairs beyond the budget accumulate there, with HTTP
request counts still broken out by status class.

## Scrape access

Mount `Registry.Handler()` at `/metrics` behind the HTTP service's authentication
boundary during transport integration. Restrict access to authorized scrapers.
The handler emits Prometheus text format 0.0.4 and marks responses
`Cache-Control: no-store` and `X-Content-Type-Options: nosniff`.

After mounting the handler, configure Prometheus to scrape over HTTPS with a
bearer credential stored in a file readable by Prometheus.

```yaml
scrape_configs:
  - job_name: ato
    scheme: https
    metrics_path: /metrics
    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/secrets/ato-scrape-token
    static_configs:
      - targets: ["ato.example.invalid:443"]
```

## Access logs

Share one `telemetry.Logger` across request handlers using the same log writer.
Use `NewLoggerWithConfig` to supply the configured `AllowedPrincipals` map and
any `ProtectedValues` (such as configured bearer tokens) so only verified
application metadata can be logged. Each call writes one JSON line with `at`
(UTC, RFC3339Nano), `role`, `method`, `operation`, `status`, `latency_ms`,
`principal`, `ingress_id`, and `error_code`. Fields are strictly validated by
source format (`role` allowlist, HTTP verb, lowercase operation slug,
configured principal or `@local`, `ingress-<32 hex>` ID, uppercase error code)
and dropped if unrecognized or listed in `ProtectedValues`. Keep Authorization
headers, cookies, raw tokens, query strings, and request bodies out of both
logging and metric inputs.
