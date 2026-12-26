package main

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/snappy"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/encoding/protowire"
)

type decodedSeries struct {
	names  []string // in wire order
	labels map[string]string
	value  float64
	ts     int64
}

func (s decodedSeries) stale() bool { return math.Float64bits(s.value) == staleNaNBits }

// fields calls fn for every field of an encoded protobuf message. b holds
// length-delimited values, n all others.
func fields(t *testing.T, msg []byte, fn func(num protowire.Number, b []byte, n uint64)) {
	t.Helper()
	for len(msg) > 0 {
		num, typ, n := protowire.ConsumeTag(msg)
		if n < 0 {
			t.Fatalf("bad tag: %v", protowire.ParseError(n))
		}
		msg = msg[n:]
		var b []byte
		var v uint64
		switch typ {
		case protowire.BytesType:
			b, n = protowire.ConsumeBytes(msg)
		case protowire.Fixed64Type:
			v, n = protowire.ConsumeFixed64(msg)
		case protowire.VarintType:
			v, n = protowire.ConsumeVarint(msg)
		default:
			t.Fatalf("unexpected wire type %v", typ)
		}
		if n < 0 {
			t.Fatalf("bad field: %v", protowire.ParseError(n))
		}
		msg = msg[n:]
		fn(num, b, v)
	}
}

func decodeRequest(t *testing.T, body []byte) []decodedSeries {
	t.Helper()
	raw, err := snappy.Decode(nil, body)
	if err != nil {
		t.Fatalf("snappy: %v", err)
	}
	var out []decodedSeries
	fields(t, raw, func(_ protowire.Number, ts []byte, _ uint64) {
		s := decodedSeries{labels: map[string]string{}}
		fields(t, ts, func(num protowire.Number, b []byte, _ uint64) {
			if num == 1 {
				var kv [3]string
				fields(t, b, func(num protowire.Number, b []byte, _ uint64) { kv[num] = string(b) })
				s.names = append(s.names, kv[1])
				s.labels[kv[1]] = kv[2]
				return
			}
			fields(t, b, func(num protowire.Number, _ []byte, n uint64) {
				if num == 1 {
					s.value = math.Float64frombits(n)
				} else {
					s.ts = int64(n)
				}
			})
		})
		out = append(out, s)
	})
	return out
}

func testConfig(url string) remoteWriteConfig {
	return remoteWriteConfig{url: url, interval: time.Hour, timeout: 5 * time.Second, queueSize: 10}
}

func newTestWriter(t *testing.T, cfg remoteWriteConfig, c prometheus.Collector) *remoteWriter {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	w, err := newRemoteWriter(cfg, reg)
	if err != nil {
		t.Fatal(err)
	}
	w.minBackoff, w.maxBackoff = time.Millisecond, 5*time.Millisecond
	return w
}

func gather(t *testing.T, w *remoteWriter, ts int64) []decodedSeries {
	t.Helper()
	mfs, err := w.gatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	return decodeRequest(t, w.buildRequest(mfs, ts))
}

func TestRemoteWriteEncoding(t *testing.T) {
	cfg := testConfig("http://localhost/")
	cfg.labels = map[string]string{"job": "yocto", "Zone": "a", "unit": "ignored", "empty": ""}
	w := newTestWriter(t, cfg, staticCollector{
		{"temperature", "°C", "M.temperature", -19.14},
		{"genericSensor1", "", "M.genericSensor1", 0},
	})

	got := gather(t, w, 1234567890123)
	if len(got) != 2 {
		t.Fatalf("got %d series, want 2", len(got))
	}
	wantLabels := []map[string]string{
		// The sensor's unit is empty, so it is not sent
		{"__name__": "genericSensor1", "hardwareId": "M.genericSensor1", "job": "yocto", "Zone": "a"},
		{"__name__": "temperature", "hardwareId": "M.temperature", "unit": "°C", "job": "yocto", "Zone": "a"},
	}
	for i, value := range []float64{0, -19.14} {
		s := got[i]
		if !reflect.DeepEqual(s.labels, wantLabels[i]) {
			t.Errorf("labels = %v, want %v", s.labels, wantLabels[i])
		}
		if !slices.IsSorted(s.names) || len(s.names) != len(s.labels) {
			t.Errorf("label names not sorted and unique: %v", s.names)
		}
		if s.value != value || s.ts != 1234567890123 {
			t.Errorf("sample = %v @ %d", s.value, s.ts)
		}
	}
}

// changingCollector returns whatever readings it currently holds.
type changingCollector struct{ readings staticCollector }

func (c *changingCollector) Describe(chan<- *prometheus.Desc)    {}
func (c *changingCollector) Collect(ch chan<- prometheus.Metric) { c.readings.Collect(ch) }

func TestRemoteWriteStaleness(t *testing.T) {
	temp := reading{"temperature", "'C", "M.temperature", 20}
	hum := reading{"humidity", "%", "M.humidity", 50}
	c := &changingCollector{staticCollector{temp, hum}}
	w := newTestWriter(t, testConfig("http://localhost/"), c)

	for _, s := range gather(t, w, 1) {
		if s.stale() {
			t.Errorf("unexpected stale marker for %v", s.labels)
		}
	}

	c.readings = staticCollector{temp}
	got := gather(t, w, 2)
	if len(got) != 2 {
		t.Fatalf("got %d series, want 2", len(got))
	}
	for _, s := range got {
		if s.stale() != (s.labels["__name__"] == "humidity") {
			t.Errorf("%v: stale = %v", s.labels, s.stale())
		}
	}

	// The marker is sent once only
	if got := gather(t, w, 3); len(got) != 1 || got[0].stale() {
		t.Errorf("third request = %+v, want temperature only", got)
	}
}

// receiver records requests, answering with the given statuses in turn and
// 204 after that.
type receiver struct {
	*httptest.Server
	mu       sync.Mutex
	statuses []int
	bodies   [][]byte
	headers  []http.Header
	got      chan struct{}
}

func newReceiver(t *testing.T, statuses ...int) *receiver {
	r := &receiver{statuses: statuses, got: make(chan struct{}, 100)}
	r.Server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		defer r.mu.Unlock()
		if req.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", req.Method)
		}
		status := http.StatusNoContent
		if len(r.statuses) > 0 {
			status, r.statuses = r.statuses[0], r.statuses[1:]
		}
		r.bodies = append(r.bodies, body)
		r.headers = append(r.headers, req.Header)
		if status/100 == 3 {
			rw.Header().Set("Location", "/elsewhere")
		}
		rw.WriteHeader(status)
		r.got <- struct{}{}
	}))
	t.Cleanup(r.Close)
	return r
}

func TestRemoteWriteRetries(t *testing.T) {
	tests := []struct {
		name     string
		statuses []int
		want     int // number of requests
	}{
		{"success", []int{200}, 1},
		{"server errors", []int{500, 503}, 3},
		{"too many requests", []int{429}, 2},
		{"bad request", []int{400}, 1},
		{"redirect", []int{302}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newReceiver(t, tt.statuses...)
			w := newTestWriter(t, testConfig(r.URL), staticCollector{})
			w.send(t.Context(), t.Context(), []byte("x"))
			if len(r.bodies) != tt.want {
				t.Errorf("got %d requests, want %d", len(r.bodies), tt.want)
			}
		})
	}
}

func TestRemoteWriteRun(t *testing.T) {
	r := newReceiver(t, 500)
	cfg := testConfig(r.URL)
	cfg.headers = map[string]string{"X-Scope-OrgID": "home"}
	w := newTestWriter(t, cfg, staticCollector{{"temperature", "'C", "M.temperature", 20}})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { w.run(ctx); close(done) }()
	<-r.got // failed
	<-r.got // retried
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return")
	}

	if len(r.bodies) != 3 {
		t.Fatalf("got %d requests, want 3", len(r.bodies))
	}
	first, last := decodeRequest(t, r.bodies[1]), decodeRequest(t, r.bodies[2])
	if len(first) != 1 || first[0].value != 20 {
		t.Errorf("first sample = %+v", first)
	}
	if len(last) != 1 || !last[0].stale() || last[0].ts <= first[0].ts {
		t.Errorf("final sample = %+v, want a later stale marker", last)
	}
	for name, want := range map[string]string{
		"Content-Encoding":                  "snappy",
		"Content-Type":                      "application/x-protobuf",
		"User-Agent":                        "yocto-exporter/dev",
		"X-Prometheus-Remote-Write-Version": "0.1.0",
		"X-Scope-OrgID":                     "home",
	} {
		if got := r.headers[0].Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestRemoteWriteShutdownIsBounded(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	defer srv.Close()
	defer close(block)

	w := newTestWriter(t, testConfig(srv.URL), staticCollector{{"temperature", "'C", "M.temperature", 20}})
	w.flushTimeout = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	start := time.Now()
	w.active = map[string]struct{}{"": {}}
	w.run(ctx)
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("shutdown took %s", d)
	}
}

func TestRemoteWriteQueueDropsOldest(t *testing.T) {
	cfg := testConfig("http://localhost/")
	cfg.queueSize = 2
	w := newTestWriter(t, cfg, staticCollector{})
	for _, s := range []string{"a", "b", "c"} {
		w.enqueue([]byte(s))
	}
	if got := string(<-w.queue) + string(<-w.queue); got != "bc" {
		t.Errorf("queue = %q, want bc", got)
	}
}

func TestRemoteWriteConfig(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		mod      func(*remoteWriteConfig)
		wantAuth string
		wantErr  string
	}{
		{name: "no auth", mod: func(c *remoteWriteConfig) {}},
		{name: "basic", mod: func(c *remoteWriteConfig) { c.username, c.passwordFile = "u", secret }, wantAuth: "Basic dTpzM2NyZXQ="},
		{name: "bearer", mod: func(c *remoteWriteConfig) { c.bearerTokenFile = secret }, wantAuth: "Bearer s3cret"},
		{name: "both", mod: func(c *remoteWriteConfig) { c.username, c.passwordFile, c.bearerTokenFile = "u", secret, secret }, wantErr: "only one"},
		{name: "username only", mod: func(c *remoteWriteConfig) { c.username = "u" }, wantErr: "together"},
		{name: "missing file", mod: func(c *remoteWriteConfig) { c.bearerTokenFile = secret + "x" }, wantErr: "no such file"},
		{name: "scheme", mod: func(c *remoteWriteConfig) { c.url = "localhost:9090" }, wantErr: "invalid URL"},
		{name: "interval", mod: func(c *remoteWriteConfig) { c.interval = 0 }, wantErr: "interval"},
		{name: "queue", mod: func(c *remoteWriteConfig) { c.queueSize = 0 }, wantErr: "queue"},
		{name: "label", mod: func(c *remoteWriteConfig) { c.labels = map[string]string{"a-b": "x"} }, wantErr: "invalid label"},
		{name: "reserved label", mod: func(c *remoteWriteConfig) { c.labels = map[string]string{"__name__": "x"} }, wantErr: "invalid label"},
		{name: "reserved header", mod: func(c *remoteWriteConfig) { c.headers = map[string]string{"content-type": "x"} }, wantErr: "reserved"},
		{name: "header value", mod: func(c *remoteWriteConfig) { c.headers = map[string]string{"X-A": "x\ny"} }, wantErr: "invalid header"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig("http://localhost/")
			tt.mod(&cfg)
			w, err := newRemoteWriter(cfg, prometheus.NewRegistry())
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := w.headers.Get("Authorization"); got != tt.wantAuth {
				t.Errorf("Authorization = %q, want %q", got, tt.wantAuth)
			}
		})
	}
}

func TestParseRetryAfter(t *testing.T) {
	if got := parseRetryAfter("7"); got != 7*time.Second {
		t.Errorf("seconds: got %s", got)
	}
	date := time.Now().Add(time.Minute).UTC().Format(http.TimeFormat)
	if got := parseRetryAfter(date); got < 50*time.Second || got > time.Minute {
		t.Errorf("date: got %s", got)
	}
	for _, v := range []string{"", "-1", "soon"} {
		if got := parseRetryAfter(v); got != 0 {
			t.Errorf("%q: got %s, want 0", v, got)
		}
	}
}
