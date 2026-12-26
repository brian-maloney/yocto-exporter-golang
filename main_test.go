package main

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

func TestStringMapSet(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantKey string
		wantVal string
		wantErr bool
	}{
		{name: "simple", input: "temperature='C", wantKey: "temperature", wantVal: "'C"},
		{name: "value containing equals", input: "humidity=a=b", wantKey: "humidity", wantVal: "a=b"},
		{name: "empty value", input: "pressure=", wantKey: "pressure", wantVal: ""},
		{name: "utf8 value", input: "temperature=°C", wantKey: "temperature", wantVal: "°C"},
		{name: "missing separator", input: "temperature", wantErr: true},
		{name: "empty", input: "", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := make(stringMap)
			err := m.Set(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Set(%q) succeeded, want error", tt.input)
				}
				return
			}
			if err != nil {
				t.Fatalf("Set(%q) returned error: %v", tt.input, err)
			}
			if got, ok := m[tt.wantKey]; !ok || got != tt.wantVal {
				t.Fatalf("Set(%q): m[%q] = %q (present=%v), want %q", tt.input, tt.wantKey, got, ok, tt.wantVal)
			}
		})
	}
}

func TestStringMapRepeatedSet(t *testing.T) {
	m := make(stringMap)
	for _, v := range []string{"temperature='C", "humidity=%", "temperature=C"} {
		if err := m.Set(v); err != nil {
			t.Fatalf("Set(%q): %v", v, err)
		}
	}
	if len(m) != 2 {
		t.Fatalf("len(m) = %d, want 2", len(m))
	}
	if m["temperature"] != "C" {
		t.Fatalf("later value should win: m[temperature] = %q", m["temperature"])
	}
	if !strings.Contains(m.String(), "humidity:%") {
		t.Fatalf("String() = %q, want it to include humidity:%%", m.String())
	}
}

func TestResolveUnit(t *testing.T) {
	e := &YoctoExporter{unitOverrides: map[string]string{"temperature": "'C"}}

	if got := e.resolveUnit("temperature", "°C"); got != "'C" {
		t.Errorf("override not applied: got %q", got)
	}
	if got := e.resolveUnit("humidity", "% RH"); got != "% RH" {
		t.Errorf("reported unit changed: got %q", got)
	}
	// 0xB0 is a Latin-1 degree sign, which is not valid UTF-8 on its own.
	if got := e.resolveUnit("pressure", "\xb0C"); got != "?C" {
		t.Errorf("invalid UTF-8 not replaced: got %q", got)
	}
}

func TestNewSensorMetric(t *testing.T) {
	m, err := newSensorMetric("", "temperature", "'C", "METEOMK1-D6150.temperature", 19.14)
	if err != nil {
		t.Fatalf("newSensorMetric: %v", err)
	}

	var pb dto.Metric
	if err := m.Write(&pb); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := pb.GetGauge().GetValue(); got != 19.14 {
		t.Errorf("value = %v, want 19.14", got)
	}
	labels := map[string]string{}
	for _, lp := range pb.GetLabel() {
		labels[lp.GetName()] = lp.GetValue()
	}
	if labels["unit"] != "'C" || labels["hardwareId"] != "METEOMK1-D6150.temperature" {
		t.Errorf("labels = %v", labels)
	}
	if !strings.Contains(m.Desc().String(), `fqName: "temperature"`) {
		t.Errorf("desc = %s", m.Desc())
	}
}

func TestNewSensorMetricPrefix(t *testing.T) {
	m, err := newSensorMetric("yoctopuce_", "temperature", "'C", "METEOMK1-D6150.temperature", 19.14)
	if err != nil {
		t.Fatalf("newSensorMetric: %v", err)
	}
	if !strings.Contains(m.Desc().String(), `fqName: "yoctopuce_temperature"`) {
		t.Errorf("desc = %s", m.Desc())
	}
}

func TestValidateMetricPrefix(t *testing.T) {
	for _, prefix := range []string{"", "yoctopuce_", "home:yocto_", "_x1"} {
		if err := validateMetricPrefix(prefix); err != nil {
			t.Errorf("validateMetricPrefix(%q) = %v, want nil", prefix, err)
		}
	}
	for _, prefix := range []string{"1yocto_", "yocto-", "yocto.", "yocto ", "yocto_\n", "é_"} {
		if err := validateMetricPrefix(prefix); err == nil {
			t.Errorf("validateMetricPrefix(%q) = nil, want an error", prefix)
		}
	}
}

type reading struct {
	funcId, unit, hwId string
	value              float64
}

// staticCollector emits fixed sensor readings through newSensorMetric so the
// exposition format can be checked without hardware.
type staticCollector []reading

func (c staticCollector) Describe(chan<- *prometheus.Desc) {}

func (c staticCollector) Collect(ch chan<- prometheus.Metric) {
	for _, r := range c {
		m, err := newSensorMetric("", r.funcId, r.unit, r.hwId, r.value)
		if err != nil {
			panic(err)
		}
		ch <- m
	}
}

func TestExposition(t *testing.T) {
	c := staticCollector{
		{"temperature", "'C", "METEOMK1-D6150.temperature", 19.14},
		{"humidity", "% RH", "METEOMK1-D6150.humidity", 49.1},
	}

	want := `
# HELP humidity Current humidity reading
# TYPE humidity gauge
humidity{hardwareId="METEOMK1-D6150.humidity",unit="% RH"} 49.1
# HELP temperature Current temperature reading
# TYPE temperature gauge
temperature{hardwareId="METEOMK1-D6150.temperature",unit="'C"} 19.14
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(want)); err != nil {
		t.Fatal(err)
	}
}

func TestExpositionMultipleDevices(t *testing.T) {
	c := staticCollector{
		{"temperature", "'C", "METEOMK1-A.temperature", 19.14},
		{"temperature", "'C", "METEOMK1-B.temperature", 21.5},
	}
	if n := testutil.CollectAndCount(c, "temperature"); n != 2 {
		t.Fatalf("got %d temperature series, want 2", n)
	}
}
