# syntax=docker/dockerfile:1
#
# Fully static build: musl libc, libstdc++ and libusb are all linked into the
# binary, so it has no runtime dependencies and runs on any Linux regardless of
# its glibc version. The runtime image holds only the binary and
# the CA certificates needed for remote write over HTTPS.

FROM golang:1.27-alpine AS builder

ARG YOCTOLIB_VERSION=v2.1.17561
ARG LIBUSB_VERSION=1.0.30
# SHA-256 of libusb-${LIBUSB_VERSION}.tar.bz2 (release signature checked
# against the libusb project's KEYS file when this was pinned)
ARG LIBUSB_SHA256=fea36f34f9156400209595e300840767ab1a385ede1dc7ee893015aea9c6dbaf

RUN apk add --no-cache build-base ca-certificates linux-headers git

# libusb from source, without udev: there is no static libudev, and udev is
# not running inside containers anyway. Device discovery falls back to sysfs.
WORKDIR /src
ADD --checksum=sha256:${LIBUSB_SHA256} \
    https://github.com/libusb/libusb/releases/download/v${LIBUSB_VERSION}/libusb-${LIBUSB_VERSION}.tar.bz2 \
    /src/
RUN tar xjf libusb-${LIBUSB_VERSION}.tar.bz2 \
    && cd libusb-${LIBUSB_VERSION} \
    && ./configure --prefix=/usr --disable-udev --enable-static --disable-shared \
    && make -j"$(nproc)" install

WORKDIR /app

# Clone the Yoctopuce library
RUN git clone --depth 1 --branch ${YOCTOLIB_VERSION} https://github.com/yoctopuce/yoctolib_cpp.git

# Copy the project files (yoctolib_cpp is excluded via .dockerignore)
COPY . .

# Local fixes to yoctolib (see the comments inside each patch)
RUN for p in patches/*.patch; do git -C yoctolib_cpp apply "../$p"; done

ENV GOMODCACHE=/app/.cache/go-mod
ENV GOCACHE=/app/.cache/go-build

# Build argument for version injection
ARG VERSION

# Build, then refuse to continue if the result is not actually static
RUN make STATIC=1 ${VERSION:+VERSION=$VERSION} \
    && strip yocto-exporter \
    && if readelf -l yocto-exporter | grep -q INTERP; then \
           echo "yocto-exporter is dynamically linked" >&2; exit 1; \
       fi

# Final stage: just the binary and CA certificates
FROM scratch

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/

# The release workflow extracts the binary from this path
WORKDIR /root/
COPY --from=builder /app/yocto-exporter .

EXPOSE 8000
ENTRYPOINT ["./yocto-exporter"]
