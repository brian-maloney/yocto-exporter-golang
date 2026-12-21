# Makefile for Yocto Exporter

GOOS := $(shell go env GOOS)
GOARCH := $(shell go env GOARCH)

# Try to detect the number of CPUs to run make jobs in parallel
NPROCS = 1
ifeq ($(GOOS),darwin)
    NPROCS = $(shell sysctl -n hw.ncpu)
else ifeq ($(GOOS),linux)
    NPROCS = $(shell nproc)
endif
MAKEFLAGS += -j$(NPROCS)

# Default to osx
LIB_PATH_REL = osx
LIB_YOCTO_TARGET = $(LIB_PATH_REL)/libyocto-static.a
LIB_YAPI_TARGET = $(LIB_PATH_REL)/yapi/libyapi-static.a

ifeq ($(GOOS),linux)
    ifeq ($(GOARCH),amd64)
        LIB_PATH_REL = linux/x86_64
    endif
    ifeq ($(GOARCH),arm64)
        LIB_PATH_REL = linux/aarch64
        # yoctolib's GNUmakefile compiles aarch64 with -march=native, which
        # ties the library to the build machine's CPU (on CI, the runner's
        # Neoverse cores) and can SIGILL on older boards such as the Pi 4.
        # Target baseline ARMv8-A instead.
        EXTRA_MAKE_FLAGS = OPTS_AARCH64="-march=armv8-a -DBUILD_AARCH64 -D_GNU_SOURCE -O2"
    endif
    ifeq ($(GOARCH),386)
        LIB_PATH_REL = linux/i386
    endif
    ifeq ($(GOARCH),arm)
        LIB_PATH_REL = linux/armhf
        # yoctolib's GNUmakefile compiles armhf without optimisation. At -O0
        # gcc reserves a frame-pointer register, which leaves too few for the
        # bundled mbedtls bignum inline asm ("impossible constraints"), so
        # build with -O2 as upstream already does for armel.
        EXTRA_MAKE_FLAGS = OPTS_ARMHF="-DBUILD_ARMHF -D_GNU_SOURCE -O2"
    endif
    LIB_YOCTO_TARGET = $(LIB_PATH_REL)/libyocto-static.a
    LIB_YAPI_TARGET = $(LIB_PATH_REL)/yapi/libyapi-static.a
endif

LIB_DIR = yoctolib_cpp/Binaries/$(LIB_PATH_REL)
YAPI_LIB_DIR = yoctolib_cpp/Binaries/$(LIB_PATH_REL)/yapi

LIB_YOCTO = $(LIB_DIR)/libyocto-static.a
LIB_YAPI = $(YAPI_LIB_DIR)/libyapi-static.a

# Cache directories for Go (to avoid Seatbelt issues)
GO_CACHE_DIR = $(PWD)/.cache
GOMODCACHE = $(GO_CACHE_DIR)/go-mod
GOCACHE = $(GO_CACHE_DIR)/go-build

# Calculate version
# Allow VERSION to be set from environment/command line, otherwise try git
VERSION ?= $(shell git describe --tags --always --long 2>/dev/null || echo "dev")
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
DATE ?= $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
LDFLAGS := -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)

# STATIC=1 links a fully static binary (libc, libstdc++, libusb). It is meant
# for musl-based builds (see Dockerfile.static); a static glibc binary cannot
# reliably resolve host names.
STATIC ?= 0
GO_BUILD_FLAGS =
ifeq ($(STATIC),1)
    LDFLAGS += -linkmode=external -extldflags=-static
    GO_BUILD_FLAGS += -tags=netgo,osusergo
endif

all: build

# Ensure submodules or dependencies are present
yoctolib_cpp:
	@echo "yoctolib_cpp directory missing. Please clone it or download it."
	@exit 1

# Build the static libraries using the provided GNUmakefile
# We explicitly target the static libraries to avoid building dynamic ones or requiring xcodebuild
$(LIB_YOCTO): yoctolib_cpp
	cd yoctolib_cpp/Binaries && $(MAKE) -f GNUmakefile $(LIB_YOCTO_TARGET) $(LIB_YAPI_TARGET) $(EXTRA_MAKE_FLAGS)

# Environment shared by every go command that has to compile the cgo wrapper
GO_ENV = GOMODCACHE=$(GOMODCACHE) GOCACHE=$(GOCACHE) \
	CGO_CFLAGS="-I$(PWD)/yoctolib_cpp/Sources" \
	CGO_CXXFLAGS="-I$(PWD)/yoctolib_cpp/Sources" \
	CGO_LDFLAGS="-L$(PWD)/$(LIB_DIR) -L$(PWD)/$(YAPI_LIB_DIR) -lyocto-static -lyapi-static"

$(GOMODCACHE) $(GOCACHE):
	@mkdir -p $@

# Go build command
build: $(LIB_YOCTO) | $(GOMODCACHE) $(GOCACHE)
	$(GO_ENV) go build $(GO_BUILD_FLAGS) -ldflags "$(LDFLAGS)" -o yocto-exporter

# Run unit tests (needs the Yoctopuce libraries to link the cgo wrapper)
test: $(LIB_YOCTO) | $(GOMODCACHE) $(GOCACHE)
	$(GO_ENV) go test -race -count=1 ./...

vet: $(LIB_YOCTO) | $(GOMODCACHE) $(GOCACHE)
	$(GO_ENV) go vet ./...

# Fail if go.mod/go.sum are not tidy
tidy-check: | $(GOMODCACHE) $(GOCACHE)
	$(GO_ENV) go mod tidy -diff

version:
	@echo $(VERSION)

clean:
	cd yoctolib_cpp/Binaries && $(MAKE) -f GNUmakefile clean
	rm -f yocto-exporter
	rm -rf $(GO_CACHE_DIR)

.PHONY: all build test vet tidy-check version clean
