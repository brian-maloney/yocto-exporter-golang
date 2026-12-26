package main

/*
#cgo LDFLAGS: -lpthread
#cgo darwin LDFLAGS: -framework IOKit -framework CoreFoundation
#cgo linux LDFLAGS: -lusb-1.0

#include "yocto_wrapper.h"
#include <stdlib.h>
*/
import "C"

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/common/expfmt"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

type stringMap map[string]string

func (m stringMap) String() string {
	return fmt.Sprintf("%v", map[string]string(m))
}

func (m stringMap) Set(value string) error {
	parts := strings.SplitN(value, "=", 2)
	if len(parts) != 2 {
		return fmt.Errorf("invalid format, expected key=value")
	}
	m[parts[0]] = parts[1]
	return nil
}

func main() {
	var (
		listenAddress = flag.String("listen-address", ":8000", "The address to listen on for HTTP requests.")
		metricsPath   = flag.String("metrics-path", "/metrics", "Path under which to serve metrics.")
		metricPrefix  = flag.String("metric-prefix", "", "Prefix for the name of every sensor metric (e.g., 'yoctopuce_').")
		hubURL        = flag.String("hub-url", "usb", "Yoctopuce Hub URL (e.g., 'usb', '127.0.0.1:4444', '192.168.1.10').")
		oneshot       = flag.Bool("oneshot", false, "Run once and output metrics to stdout, then exit.")
		showVersion   = flag.Bool("version", false, "Print version information and exit.")
		unitOverrides = make(stringMap)
		rwLabels      = make(stringMap)
		rwHeaders     = make(stringMap)
		rwConfig      remoteWriteConfig
	)
	flag.Var(&unitOverrides, "override-unit", "Override unit for a specific functionId (e.g., -override-unit temperature='C). Can be repeated.")
	flag.StringVar(&rwConfig.url, "remote-write-url", "", "Prometheus remote-write endpoint to push sensor readings to (e.g., 'http://prometheus:9090/api/v1/write'). Disabled if empty.")
	flag.DurationVar(&rwConfig.interval, "remote-write-interval", 15*time.Second, "How often to read the sensors and push the readings.")
	flag.DurationVar(&rwConfig.timeout, "remote-write-timeout", 30*time.Second, "Timeout for each remote-write request.")
	flag.IntVar(&rwConfig.queueSize, "remote-write-queue-size", 1000, "Number of intervals to buffer while the remote-write endpoint is unavailable. The oldest readings are dropped when full.")
	flag.Var(&rwLabels, "remote-write-label", "Label to add to every pushed series (e.g., -remote-write-label job=yocto). Can be repeated.")
	flag.Var(&rwHeaders, "remote-write-header", "HTTP header to add to remote-write requests (e.g., -remote-write-header X-Scope-OrgID=home). Can be repeated.")
	flag.StringVar(&rwConfig.username, "remote-write-username", "", "Username for remote-write basic authentication.")
	flag.StringVar(&rwConfig.passwordFile, "remote-write-password-file", "", "File containing the password for remote-write basic authentication.")
	flag.StringVar(&rwConfig.bearerTokenFile, "remote-write-bearer-token-file", "", "File containing the bearer token for remote-write authentication.")
	flag.Parse()
	rwConfig.labels = rwLabels
	rwConfig.headers = rwHeaders

	if *showVersion {
		fmt.Printf("yocto-exporter version: %s\n", version)
		fmt.Printf("Git commit:             %s\n", commit)
		fmt.Printf("Go version:             %s\n", runtime.Version())
		fmt.Printf("Built:                  %s\n", date)
		fmt.Printf("OS/Arch:                %s/%s\n", runtime.GOOS, runtime.GOARCH)
		os.Exit(0)
	}

	if err := validateMetricPrefix(*metricPrefix); err != nil {
		fmt.Printf("Metric prefix error: %v\n", err)
		os.Exit(1)
	}

	// Create a custom collector that reads every sensor on each scrape
	exporter := &YoctoExporter{
		metricPrefix:  *metricPrefix,
		unitOverrides: unitOverrides,
	}

	var writer *remoteWriter
	if rwConfig.url != "" && !*oneshot {
		// Push only the sensor readings, not the exporter's own runtime metrics
		reg := prometheus.NewRegistry()
		reg.MustRegister(exporter)

		var err error
		if writer, err = newRemoteWriter(rwConfig, reg); err != nil {
			fmt.Printf("Remote write configuration error: %v\n", err)
			os.Exit(1)
		}
	}

	errmsg := C.malloc(256)
	defer C.free(errmsg)

	cHubURL := C.CString(*hubURL)
	defer C.free(unsafe.Pointer(cHubURL))

	if res := C.yocto_RegisterHub(cHubURL, (*C.char)(errmsg), 256); res != 0 {
		fmt.Printf("Init error: %s\n", C.GoString((*C.char)(errmsg)))
		os.Exit(1)
	}
	defer C.yocto_FreeAPI()

	if *oneshot {
		reg := prometheus.NewRegistry()
		reg.MustRegister(exporter)

		mfs, err := reg.Gather()
		if err != nil {
			log.Fatalf("Error gathering metrics: %v", err)
		}

		enc := expfmt.NewEncoder(os.Stdout, expfmt.NewFormat(expfmt.TypeTextPlain))
		for _, mf := range mfs {
			if err := enc.Encode(mf); err != nil {
				log.Fatalf("Error encoding metric: %v", err)
			}
		}
		return
	}

	prometheus.MustRegister(exporter)

	mux := http.NewServeMux()
	mux.Handle(*metricsPath, promhttp.Handler())
	server := &http.Server{
		Addr:              *listenAddress,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	fmt.Printf("Starting exporter on %s%s monitoring hub '%s'\n", *listenAddress, *metricsPath, *hubURL)
	if writer == nil {
		log.Fatal(server.ListenAndServe())
	}

	go func() {
		log.Fatal(server.ListenAndServe())
	}()

	// On shutdown the writer flushes its queue and marks its series stale
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop) // a second signal exits immediately
	fmt.Printf("Pushing to %s every %s\n", writer.url.Redacted(), writer.interval)
	writer.run(ctx)
	// Exit directly: a scrape may still be using the Yoctopuce API, so it is
	// not safe to run the deferred cleanup
	os.Exit(0)
}

// YoctoExporter is a prometheus.Collector that reads every Yoctopuce sensor
// on each scrape.
type YoctoExporter struct {
	metricPrefix  string
	unitOverrides map[string]string

	// mu serializes scrapes: the Yoctopuce API is not safe for concurrent
	// device enumeration from multiple goroutines.
	mu sync.Mutex
}

func (e *YoctoExporter) Describe(ch chan<- *prometheus.Desc) {
	// Metrics are discovered dynamically during Collect, which makes this an
	// unchecked collector.
}

func (e *YoctoExporter) Collect(ch chan<- prometheus.Metric) {
	e.mu.Lock()
	defer e.mu.Unlock()

	var errBuf [256]C.char
	if res := C.yocto_UpdateCheck(&errBuf[0], 256); res != 0 {
		log.Printf("Error updating device list: %s", C.GoString(&errBuf[0]))
	}

	s := C.yocto_FirstSensor()
	for s != nil {
		var buf [256]C.char

		C.yocto_GetFunctionId(s, &buf[0], 256)
		funcId := C.GoString(&buf[0])

		C.yocto_GetUnit(s, &buf[0], 256)
		unit := e.resolveUnit(funcId, C.GoString(&buf[0]))

		C.yocto_GetHardwareId(s, &buf[0], 256)
		hwId := C.GoString(&buf[0])

		val := float64(C.yocto_GetCurrentValue(s))

		if m, err := newSensorMetric(e.metricPrefix, funcId, unit, hwId, val); err != nil {
			log.Printf("Skipping sensor %s: %v", hwId, err)
		} else {
			ch <- m
		}

		s = C.yocto_NextSensor(s)
	}
}

// resolveUnit returns the configured override for funcId if there is one,
// otherwise the unit reported by the device with invalid UTF-8 replaced.
func (e *YoctoExporter) resolveUnit(funcId, reported string) string {
	if override, ok := e.unitOverrides[funcId]; ok {
		return override
	}
	return strings.ToValidUTF8(reported, "?")
}

// validateMetricPrefix checks that prefix can start a metric name. An empty
// prefix leaves the names unchanged.
func validateMetricPrefix(prefix string) error {
	if prefix != "" && !metricNameRE.MatchString(prefix) {
		return fmt.Errorf("invalid prefix %q: only letters, digits, '_' and ':' are allowed, and it cannot start with a digit", prefix)
	}
	return nil
}

// newSensorMetric builds the gauge sample for a single sensor reading. The
// metric is named after the sensor's functionId, preceded by prefix, and
// labelled with its unit and hardwareId so identical sensors on different
// devices stay distinct.
func newSensorMetric(prefix, funcId, unit, hwId string, val float64) (prometheus.Metric, error) {
	desc := prometheus.NewDesc(
		prefix+funcId,
		"Current "+funcId+" reading",
		[]string{"unit", "hardwareId"},
		nil,
	)
	return prometheus.NewConstMetric(desc, prometheus.GaugeValue, val, unit, hwId)
}
