# Yocto Exporter (Golang Version)

[![CI](https://github.com/brian-maloney/yocto-exporter-golang/actions/workflows/ci.yml/badge.svg)](https://github.com/brian-maloney/yocto-exporter-golang/actions/workflows/ci.yml)

A Prometheus exporter for Yoctopuce sensors, written in Go. This project is a Go-based implementation of the original [Python Yocto Exporter](https://github.com/brian-maloney/yocto-exporter).

## Features

- **Multi-Sensor Support**: Automatically discovers all supported Yoctopuce sensors (Temperature, Humidity, Pressure, Light, etc.).
- **Multi-Device Support**: Correctly handles multiple identical sensors on the same or different devices using labels for `hardwareId`.
- **Unit Overrides**: Flexible unit overriding via command line to ensure compatibility with existing deployments or to fix encoding issues.
- **Remote Write**: Optionally pushes readings to any Prometheus [Remote-Write 1.0](https://prometheus.io/docs/specs/prw/remote_write_spec/) receiver, for sensors that Prometheus cannot scrape directly.
- **One-shot Mode**: Output metrics once to stdout and exit—perfect for debugging and automation scripts.
- **Dockerized**: The image contains only the statically linked binary and CA certificates (about 10MB), published for amd64, arm64, 386 and armv7.
- **High Performance**: Uses the native Yoctopuce C++ library via `cgo` for efficient device communication.
- **Portable Binaries**: Linux release binaries are fully static (musl), so they run on any distribution regardless of its glibc version.
- **Version Reporting**: Includes a `-version` flag to track the specific build and git commit.

## Installation

### Prerequisites

- Go 1.26 or later
- A C++ compiler (gcc/g++, or Xcode command line tools on macOS)
- `libusb-1.0` development headers (Linux)
- The [Yoctopuce C++ library](https://github.com/yoctopuce/yoctolib_cpp), cloned into `yoctolib_cpp/` (the version used for releases is pinned as `YOCTOLIB_VERSION` in the `Dockerfile`)

### From Source

```bash
git clone https://github.com/brian-maloney/yocto-exporter-golang.git
cd yocto-exporter-golang

# Fetch the Yoctopuce C++ library at the pinned version
git clone --depth 1 --branch "$(sed -n 's/^ARG YOCTOLIB_VERSION=//p' Dockerfile)" \
    https://github.com/yoctopuce/yoctolib_cpp.git

# Apply local fixes to the library
for p in patches/*.patch; do git -C yoctolib_cpp apply "../$p"; done

# Build the binary
make

# Run vet and the unit tests
make vet test
```

On Linux this links dynamically against the system's libc and libusb. The static release binaries are built by the `Dockerfile`.

### Docker

```bash
docker build -t yocto-exporter .
```

## Usage

```bash
./yocto-exporter [flags]
```

### Flags

| Flag | Description | Default |
| :--- | :--- | :--- |
| `-hub-url` | Yoctopuce Hub URL (e.g., `usb`, `127.0.0.1:4444`, `192.168.1.10`) | `usb` |
| `-listen-address` | The address to listen on for HTTP requests | `:8000` |
| `-metrics-path` | Path under which to serve metrics | `/metrics` |
| `-metric-prefix` | Prefix for the name of every sensor metric (e.g., `yoctopuce_`) | |
| `-override-unit` | Override unit for a specific functionId (e.g., `temperature='C`). Can be repeated. | |
| `-oneshot` | Run once and output metrics to stdout, then exit | `false` |
| `-remote-write-url` | Remote-write endpoint to push sensor readings to; disabled if empty | |
| `-remote-write-interval` | How often to read the sensors and push the readings | `15s` |
| `-remote-write-timeout` | Timeout for each remote-write request | `30s` |
| `-remote-write-queue-size` | Number of intervals to buffer while the endpoint is unavailable | `1000` |
| `-remote-write-label` | Label to add to every pushed series (e.g., `job=yocto`). Can be repeated. | |
| `-remote-write-header` | HTTP header to add to each request (e.g., `X-Scope-OrgID=home`). Can be repeated. | |
| `-remote-write-username` | Username for basic authentication | |
| `-remote-write-password-file` | File containing the basic authentication password | |
| `-remote-write-bearer-token-file` | File containing a bearer token | |
| `-version` | Print version information and exit | `false` |

### Examples

**Normal operation:**
```bash
./yocto-exporter -hub-url usb -listen-address :8000
```

**Overriding temperature units for legacy compatibility:**
```bash
./yocto-exporter -override-unit temperature="'C"
```

**Prefixing metric names (`temperature` becomes `yoctopuce_temperature`):**
```bash
./yocto-exporter -metric-prefix yoctopuce_
```

**Testing sensor discovery:**
```bash
./yocto-exporter -oneshot
```

**Running via Docker:**
```bash
docker run --rm -p 8000:8000 yocto-exporter:latest -hub-url usb
```

**Pushing to Prometheus with remote write:**
```bash
./yocto-exporter -remote-write-url http://prometheus:9090/api/v1/write \
    -remote-write-label job=yocto -remote-write-label instance=greenhouse
```

## Remote Write

With `-remote-write-url` set, the exporter pushes sensor readings in addition to serving them on `/metrics`. Prometheus itself accepts them when started with `--web.enable-remote-write-receiver`.

- Only sensor readings are pushed, not the exporter's own `go_*` and `process_*` metrics.
- Prometheus adds `job` and `instance` labels when scraping but not to pushed series. Set them with `-remote-write-label` if you need them.
- Network errors and `5xx` or `429` responses are retried with exponential backoff. Meanwhile new readings are queued in memory, and the oldest are dropped once the queue is full. Other error responses are logged and those readings are dropped, as the specification requires.
- Series are marked stale when a sensor disappears and when the exporter shuts down cleanly.
- Redirects are not followed, so use the endpoint's final URL.
- Credential files are read once at startup.
- `-oneshot` only prints metrics and never pushes them.

## Metrics

The exporter exposes metrics for every sensor function discovered. The metric name corresponds to the `functionId` of the sensor, preceded by `-metric-prefix` if set. The prefix applies to `/metrics`, `-oneshot` and remote write alike, but not to the exporter's own `go_*` and `process_*` metrics. `-override-unit` always takes the `functionId` without the prefix.

```text
# HELP temperature Current temperature reading
# TYPE temperature gauge
temperature{hardwareId="METEOMK1-D6150.temperature",unit="'C"} 19.14

# HELP humidity Current humidity reading
# TYPE humidity gauge
humidity{hardwareId="METEOMK1-D6150.humidity",unit="% RH"} 49.1
```

## Contributing

1. Fork the repository.
2. Create your feature branch (`git checkout -b feature/amazing-feature`).
3. Commit your changes (`git commit -m 'Add some amazing feature'`).
4. Push to the branch (`git push origin feature/amazing-feature`).
5. Open a Pull Request.

## License

This project is licensed under the [GPLv3 License](LICENSE) - see the LICENSE file for details.

---
*Based on the original work at [brian-maloney/yocto-exporter](https://github.com/brian-maloney/yocto-exporter).*
