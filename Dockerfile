# Use a Go builder image.
# The builder's glibc sets the minimum glibc of the released standalone
# binaries, so build on Debian 12 (bookworm, glibc 2.36) for compatibility with
# older hosts. glibc is backward compatible, so the binary runs unchanged on the
# newer trixie runtime image below. The builder must never be newer than the
# runtime image.
FROM golang:1.27-bookworm AS builder

ARG YOCTOLIB_VERSION=v2.1.17561

# Install build dependencies
RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential \
    libusb-1.0-0-dev \
    git \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app

# Clone the Yoctopuce library
RUN git clone --depth 1 --branch ${YOCTOLIB_VERSION} https://github.com/yoctopuce/yoctolib_cpp.git

# Copy the project files (yoctolib_cpp is excluded via .dockerignore)
COPY . .

# Set cache directories to local app folder to avoid permission issues if any
ENV GOMODCACHE=/app/.cache/go-mod
ENV GOCACHE=/app/.cache/go-build

# Build argument for version injection
ARG VERSION

# Build the binary
RUN if [ -n "$VERSION" ]; then \
        make VERSION=${VERSION}; \
    else \
        make; \
    fi && strip yocto-exporter

# Final stage: minimal runtime image
FROM debian:trixie-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    libusb-1.0-0 \
    ca-certificates \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /root/
COPY --from=builder /app/yocto-exporter .

EXPOSE 8000
ENTRYPOINT ["./yocto-exporter"]
