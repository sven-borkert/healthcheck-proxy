# healthcheck-proxy

`healthcheck-proxy` throttles load balancer probes for services running on the same host. It periodically checks a target port and exposes a lightweight TCP listener that mirrors the target's availability, shielding the real service from high probe rates.

## Features
- Polls a target port at a configurable interval instead of per-probe.
- Chooses the best available detection strategy (`ss`, `netstat`, `lsof`, or TCP dial).
- Opens or closes its own listener based on the target's state.
- Handles hundreds of TCP probes per second without forwarding data.
- Optional Prometheus exporter when a metrics address is supplied.

## Getting Started

Clone and build from GitHub:

```bash
git clone https://github.com/sven-borkert/healthcheck-proxy.git
cd healthcheck-proxy
go build ./cmd/healthcheck-proxy
```

Alternatively, install the latest tagged release directly:

```bash
go install github.com/sven-borkert/healthcheck-proxy/cmd/healthcheck-proxy@latest
```

Run the proxy:

```bash
./healthcheck-proxy \
  -listen-port 8081 \
  -target-port 8080 \
  -interval 3s \
  -method auto \
  -metrics-addr :9090
```

Flags:
- `-listen-port` (required): TCP port exposed to the load balancer.
- `-target-port` (required): Local TCP port to monitor on `127.0.0.1`.
- `-interval` (default `5s`): How often to check the monitored port.
- `-method` (default `auto`): Probe strategy (`auto`, `command`, `connect`).
- `-metrics-addr`: Address for the Prometheus exporter; omit the flag to disable.

On start the tool prints the initial state to stdout and only logs subsequent state changes.

## Prometheus Metrics

When `-metrics-addr` is provided, the exporter listens for HTTP on that address and exposes `/metrics` with the following series:

- `healthcheck_proxy_monitored_port_up`: Gauge set to `1` when the target is reachable, `0` otherwise.
- `healthcheck_proxy_connections_total{source="..."}`: Counter of accepted TCP probes grouped by source IP.

Example scrape configuration:

```yaml
scrape_configs:
  - job_name: healthcheck-proxy
    static_configs:
      - targets: ['localhost:9090']
```

## Development

Typical workflow:

```bash
go test ./...
go build ./cmd/healthcheck-proxy
```

The project tracks dependencies via Go modules; run `go mod tidy` after updating imports.

## License

Copyright 2026 Sven Borkert

Licensed under the Apache License, Version 2.0. You may obtain a copy of the
License in [LICENSE](LICENSE) or at
<https://www.apache.org/licenses/LICENSE-2.0>.
