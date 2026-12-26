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
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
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
		hubURL        = flag.String("hub-url", "usb", "Yoctopuce Hub URL (e.g., 'usb', '127.0.0.1:4444', '192.168.1.10').")
		oneshot       = flag.Bool("oneshot", false, "Run once and output metrics to stdout, then exit.")
		showVersion   = flag.Bool("version", false, "Print version information and exit.")
		unitOverrides = make(stringMap)
	)
	flag.Var(&unitOverrides, "override-unit", "Override unit for a specific functionId (e.g., -override-unit temperature='C). Can be repeated.")
	flag.Parse()

	if *showVersion {
		fmt.Printf("yocto-exporter version: %s\n", version)
		fmt.Printf("Git commit:             %s\n", commit)
		fmt.Printf("Go version:             %s\n", runtime.Version())
		fmt.Printf("Built:                  %s\n", date)
		fmt.Printf("OS/Arch:                %s/%s\n", runtime.GOOS, runtime.GOARCH)
		os.Exit(0)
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

	// Create a custom collector that reads every sensor on each scrape
	exporter := &YoctoExporter{
		unitOverrides: unitOverrides,
	}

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
	log.Fatal(server.ListenAndServe())
}

// YoctoExporter is a prometheus.Collector that reads every Yoctopuce sensor
// on each scrape.
type YoctoExporter struct {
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

		if m, err := newSensorMetric(funcId, unit, hwId, val); err != nil {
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

// newSensorMetric builds the gauge sample for a single sensor reading. The
// metric is named after the sensor's functionId and labelled with its unit
// and hardwareId so identical sensors on different devices stay distinct.
func newSensorMetric(funcId, unit, hwId string, val float64) (prometheus.Metric, error) {
	desc := prometheus.NewDesc(
		funcId,
		"Current "+funcId+" reading",
		[]string{"unit", "hardwareId"},
		nil,
	)
	return prometheus.NewConstMetric(desc, prometheus.GaugeValue, val, unit, hwId)
}
