package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/snappy"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/encoding/protowire"
)

// This file implements a sender for the Prometheus Remote-Write 1.0 protocol:
// https://prometheus.io/docs/specs/prw/remote_write_spec/

const (
	// staleNaNBits is the NaN bit pattern reserved for staleness markers,
	// which tell the receiver that a series has ended.
	staleNaNBits uint64 = 0x7ff0000000000002

	remoteWriteMinBackoff    = time.Second
	remoteWriteMaxBackoff    = 30 * time.Second
	remoteWriteMaxRetryAfter = 5 * time.Minute
	// remoteWriteFlushTimeout bounds how long shutdown waits for queued
	// samples and the final staleness markers to be delivered.
	remoteWriteFlushTimeout = 5 * time.Second
)

var (
	metricNameRE = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	labelNameRE  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	headerNameRE = regexp.MustCompile("^[a-zA-Z0-9!#$%&'*+.^_`|~-]+$")

	// reservedHeaders are set by the protocol or by net/http and cannot be
	// overridden by the user.
	reservedHeaders = []string{
		"Connection",
		"Content-Encoding",
		"Content-Length",
		"Content-Type",
		"Host",
		"Transfer-Encoding",
		"User-Agent",
		"X-Prometheus-Remote-Write-Version",
	}
)

type remoteWriteConfig struct {
	url             string
	interval        time.Duration
	timeout         time.Duration
	queueSize       int
	labels          map[string]string
	headers         map[string]string
	username        string
	passwordFile    string
	bearerTokenFile string
}

// remoteWriter periodically gathers metrics and pushes them to a remote-write
// receiver. Sampling and sending run independently, so samples keep being
// taken (and queued) while the receiver is slow or unreachable.
type remoteWriter struct {
	url      *url.URL
	interval time.Duration
	labels   map[string]string
	headers  http.Header
	gatherer prometheus.Gatherer
	client   *http.Client

	// queue holds encoded requests, oldest first. A single sender drains it,
	// which keeps the samples of every series in timestamp order.
	queue chan []byte

	minBackoff, maxBackoff, flushTimeout time.Duration

	// Sampler state: the encoded label sets of the series in the previous
	// sample, and that sample's timestamp.
	active        map[string]struct{}
	lastTimestamp int64
}

func newRemoteWriter(cfg remoteWriteConfig, gatherer prometheus.Gatherer) (*remoteWriter, error) {
	u, err := url.Parse(cfg.url)
	if err != nil {
		// url.Error repeats the input, which may contain a password
		return nil, errors.New("invalid URL")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid URL %q: expected http(s)://host/path", u.Redacted())
	}
	if cfg.interval <= 0 {
		return nil, errors.New("interval must be positive")
	}
	if cfg.timeout <= 0 {
		return nil, errors.New("timeout must be positive")
	}
	if cfg.queueSize < 1 {
		return nil, errors.New("queue size must be at least 1")
	}
	for name := range cfg.labels {
		if !labelNameRE.MatchString(name) || strings.HasPrefix(name, "__") {
			return nil, fmt.Errorf("invalid label name %q", name)
		}
	}

	headers := make(http.Header)
	for name, value := range cfg.headers {
		if !headerNameRE.MatchString(name) || strings.ContainsAny(value, "\r\n\x00") {
			return nil, fmt.Errorf("invalid header %q", name)
		}
		if slices.Contains(reservedHeaders, http.CanonicalHeaderKey(name)) {
			return nil, fmt.Errorf("header %q is reserved", name)
		}
		headers.Set(name, value)
	}
	if err := setAuthorization(headers, u, cfg); err != nil {
		return nil, err
	}
	headers.Set("Content-Encoding", "snappy")
	headers.Set("Content-Type", "application/x-protobuf")
	headers.Set("User-Agent", "yocto-exporter/"+version)
	headers.Set("X-Prometheus-Remote-Write-Version", "0.1.0")

	return &remoteWriter{
		url:      u,
		interval: cfg.interval,
		labels:   cfg.labels,
		headers:  headers,
		gatherer: gatherer,
		client: &http.Client{
			Timeout: cfg.timeout,
			// net/http turns a redirected POST into a GET for 301 and 302,
			// which would silently discard samples. Report redirects instead.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		queue:        make(chan []byte, cfg.queueSize),
		minBackoff:   remoteWriteMinBackoff,
		maxBackoff:   remoteWriteMaxBackoff,
		flushTimeout: remoteWriteFlushTimeout,
	}, nil
}

// setAuthorization adds the configured credentials to headers, rejecting
// combinations where one would silently win over another.
func setAuthorization(headers http.Header, u *url.URL, cfg remoteWriteConfig) error {
	methods := 0
	for _, set := range []bool{
		headers.Get("Authorization") != "",
		u.User != nil,
		cfg.username != "",
		cfg.bearerTokenFile != "",
	} {
		if set {
			methods++
		}
	}
	if methods > 1 {
		return errors.New("only one authentication method can be configured")
	}
	if (cfg.username == "") != (cfg.passwordFile == "") {
		return errors.New("username and password file must be used together")
	}

	switch {
	case cfg.username != "":
		password, err := readSecret(cfg.passwordFile)
		if err != nil {
			return err
		}
		req := http.Request{Header: headers}
		req.SetBasicAuth(cfg.username, password)
	case cfg.bearerTokenFile != "":
		token, err := readSecret(cfg.bearerTokenFile)
		if err != nil {
			return err
		}
		if token == "" || strings.ContainsAny(token, "\r\n\x00") {
			return fmt.Errorf("%s does not contain a valid token", cfg.bearerTokenFile)
		}
		headers.Set("Authorization", "Bearer "+token)
	}
	return nil
}

func readSecret(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// run samples and sends until ctx is cancelled, then marks all series stale
// and flushes the queue, for at most flushTimeout.
func (w *remoteWriter) run(ctx context.Context) {
	sendCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(w.flushTimeout, cancel) })
	defer stop()

	go func() {
		defer close(w.queue)
		w.sampleLoop(ctx)
	}()

	for {
		select {
		case body, ok := <-w.queue:
			if !ok {
				return
			}
			w.send(ctx, sendCtx, body)
		case <-sendCtx.Done():
			// The sampler may be stuck reading a device; don't wait for it.
			return
		}
	}
}

func (w *remoteWriter) sampleLoop(ctx context.Context) {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()

	for ctx.Err() == nil {
		w.sample()
		select {
		case <-ticker.C:
		case <-ctx.Done():
		}
	}

	// Nothing will be appended to these series any more
	if len(w.active) > 0 {
		ts := max(time.Now().UnixMilli(), w.lastTimestamp+1)
		w.enqueue(w.buildRequest(nil, ts))
	}
}

// sample gathers all metrics once and queues them.
func (w *remoteWriter) sample() {
	mfs, err := w.gatherer.Gather()
	if err != nil {
		// Gather still returns everything it could collect
		log.Printf("Remote write: error gathering metrics: %v", err)
	}

	ts := time.Now().UnixMilli()
	if ts <= w.lastTimestamp {
		log.Printf("Remote write: skipping sample, the system clock went backwards")
		return
	}
	if body := w.buildRequest(mfs, ts); body != nil {
		w.enqueue(body)
	}
}

// enqueue adds a request to the queue, discarding the oldest one if it is full.
func (w *remoteWriter) enqueue(body []byte) {
	for {
		select {
		case w.queue <- body:
			return
		default:
		}
		select {
		case <-w.queue:
			log.Printf("Remote write: queue full, dropping oldest samples")
		default:
		}
	}
}

// buildRequest encodes the gauges in mfs, plus a staleness marker for every
// series that was in the previous request but is missing now, as a
// snappy-compressed WriteRequest. It returns nil if there is nothing to send.
func (w *remoteWriter) buildRequest(mfs []*dto.MetricFamily, ts int64) []byte {
	var req []byte
	current := make(map[string]struct{})

	for _, mf := range mfs {
		if !metricNameRE.MatchString(mf.GetName()) {
			log.Printf("Remote write: skipping invalid metric name %q", mf.GetName())
			continue
		}
		for _, m := range mf.GetMetric() {
			// Every sensor metric is a gauge
			if m.GetGauge() == nil {
				continue
			}
			labels := w.encodeLabels(mf.GetName(), m.GetLabel())
			current[labels] = struct{}{}
			req = appendTimeSeries(req, labels, m.GetGauge().GetValue(), ts)
		}
	}
	for labels := range w.active {
		if _, ok := current[labels]; !ok {
			req = appendTimeSeries(req, labels, math.Float64frombits(staleNaNBits), ts)
		}
	}

	w.active = current
	w.lastTimestamp = ts
	if req == nil {
		return nil
	}
	// Encode produces the block format; the framed format is not allowed
	return snappy.Encode(nil, req)
}

// encodeLabels returns the complete label set of a series as encoded
// TimeSeries.labels fields. The encoding is deterministic, so it also serves
// as the identity of the series. As in Prometheus, a series' own labels take
// precedence over the configured ones.
func (w *remoteWriter) encodeLabels(metric string, pairs []*dto.LabelPair) string {
	set := make(map[string]string, len(w.labels)+len(pairs)+1)
	for name, value := range w.labels {
		set[name] = strings.ToValidUTF8(value, "?")
	}
	for _, lp := range pairs {
		set[lp.GetName()] = lp.GetValue()
	}
	set["__name__"] = metric

	names := make([]string, 0, len(set))
	for name, value := range set {
		// An empty label value is equivalent to a missing label, and must
		// not be sent
		if value != "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	var b []byte
	for _, name := range names {
		var label []byte
		label = protowire.AppendTag(label, 1, protowire.BytesType) // Label.name
		label = protowire.AppendString(label, name)
		label = protowire.AppendTag(label, 2, protowire.BytesType) // Label.value
		label = protowire.AppendString(label, set[name])

		b = protowire.AppendTag(b, 1, protowire.BytesType) // TimeSeries.labels
		b = protowire.AppendBytes(b, label)
	}
	return string(b)
}

// appendTimeSeries appends a WriteRequest.timeseries field with one sample.
func appendTimeSeries(req []byte, labels string, value float64, ts int64) []byte {
	var sample []byte
	sample = protowire.AppendTag(sample, 1, protowire.Fixed64Type) // Sample.value
	sample = protowire.AppendFixed64(sample, math.Float64bits(value))
	sample = protowire.AppendTag(sample, 2, protowire.VarintType) // Sample.timestamp
	sample = protowire.AppendVarint(sample, uint64(ts))

	series := []byte(labels)
	series = protowire.AppendTag(series, 2, protowire.BytesType) // TimeSeries.samples
	series = protowire.AppendBytes(series, sample)

	req = protowire.AppendTag(req, 1, protowire.BytesType) // WriteRequest.timeseries
	return protowire.AppendBytes(req, series)
}

// send delivers one request, retrying recoverable errors with exponential
// backoff. Once ctx is cancelled it makes one last attempt; sendCtx aborts
// that attempt too.
func (w *remoteWriter) send(ctx, sendCtx context.Context, body []byte) {
	backoff := w.minBackoff
	for {
		shuttingDown := ctx.Err() != nil
		err := w.post(sendCtx, body)
		if err == nil {
			return
		}

		var retry *retryableError
		if !errors.As(err, &retry) || shuttingDown {
			log.Printf("Remote write: dropping samples: %v", err)
			return
		}

		// Up to 25% jitter, so that several exporters don't retry in step
		delay := backoff + rand.N(backoff/4+1)
		delay = max(delay, min(retry.after, remoteWriteMaxRetryAfter))
		backoff = min(2*backoff, w.maxBackoff)
		log.Printf("Remote write: retrying in %s: %v", delay.Round(time.Millisecond), err)

		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
		}
	}
}

// retryableError is a failure that may succeed if the request is sent again.
type retryableError struct {
	err   error
	after time.Duration // minimum delay requested by the receiver, if any
}

func (e *retryableError) Error() string { return e.err.Error() }
func (e *retryableError) Unwrap() error { return e.err }

func (w *remoteWriter) post(ctx context.Context, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url.String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header = w.headers.Clone()

	resp, err := w.client.Do(req)
	if err != nil {
		return &retryableError{err: err}
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))

	if resp.StatusCode/100 == 2 {
		return nil
	}
	err = fmt.Errorf("receiver returned %s: %s", resp.Status, bytes.TrimSpace(msg))
	if resp.StatusCode/100 == 5 || resp.StatusCode == http.StatusTooManyRequests {
		return &retryableError{err: err, after: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	return err
}

// parseRetryAfter parses a Retry-After header, given in seconds or as a date.
// It returns 0 if the header is missing or invalid.
func parseRetryAfter(value string) time.Duration {
	if secs, err := strconv.ParseUint(value, 10, 31); err == nil {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(value); err == nil {
		return max(time.Until(t), 0)
	}
	return 0
}
