package telemetry

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// Family records a bounded metric. Counters aggregate locally in atomic
// totals, while histograms use a private SDK reader for explicit buckets.
// The process meter exports observations through OTLP when configured.
type Family struct {
	name, help                 string
	labels                     []string
	bounds                     []float64
	reader                     *sdkmetric.ManualReader
	exportCounter              metric.Int64Counter
	histogram, exportHistogram metric.Float64Histogram

	// mu protects registration and the limit. Declared counters finish
	// registration at construction and can read the same index without a lock.
	mu      sync.RWMutex
	short   map[[3]string]*metricSeries
	wide    map[string]*metricSeries
	ordered []*metricSeries
	limit   int
}

type metricSeries struct {
	values       []string
	orderKey     string
	set          attribute.Set
	opt          metric.MeasurementOption
	count        atomic.Int64
	suffix       string
	bucketLabels string
	samplePrefix string
}

type seriesKey struct {
	short [3]string
	wide  string
}

func makeSeriesKey(values []string) seriesKey {
	if len(values) <= 3 {
		return seriesKey{short: shortSeriesKey(values)}
	}
	return seriesKey{wide: wideSeriesKey(values)}
}

func shortSeriesKey(values []string) [3]string {
	switch len(values) {
	case 3:
		return [3]string{values[0], values[1], values[2]}
	case 2:
		return [3]string{values[0], values[1]}
	case 1:
		return [3]string{values[0]}
	default:
		return [3]string{}
	}
}

func wideSeriesKey(values []string) string {
	// A sequence of quoted strings keeps wider tuples distinct even when
	// label values contain separator characters.
	var quoted []byte
	for _, value := range values {
		quoted = strconv.AppendQuote(quoted, value)
	}
	return string(quoted)
}

func NewFamily(name, help string, labels []string, bounds []float64, limit int) *Family {
	return newFamily(name, help, labels, bounds, limit, "")
}

func newFamily(name, help string, labels []string, bounds []float64, limit int, unit string) *Family {
	f := &Family{name: name, help: help, labels: slices.Clone(labels), limit: limit}
	if len(labels) <= 3 {
		f.short = make(map[[3]string]*metricSeries)
	} else {
		f.wide = make(map[string]*metricSeries)
	}
	exported := otel.Meter("quivr")
	if bounds == nil {
		f.exportCounter, _ = exported.Int64Counter(name, metric.WithDescription(help), metric.WithUnit(unit))
	} else {
		f.bounds = slices.Clone(bounds)
		slices.Sort(f.bounds)
		f.reader = sdkmetric.NewManualReader()
		meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(f.reader), sdkmetric.WithCardinalityLimit(0)).Meter("quivr")
		options := []metric.Float64HistogramOption{metric.WithDescription(help), metric.WithUnit(unit), metric.WithExplicitBucketBoundaries(f.bounds...)}
		f.histogram, _ = meter.Float64Histogram(name, options...)
		f.exportHistogram, _ = exported.Float64Histogram(name, options...)
	}
	return f
}

func (f *Family) lookup(key seriesKey) *metricSeries {
	if key.wide != "" {
		return f.wide[key.wide]
	}
	return f.short[key.short]
}

func (f *Family) newSeries(values []string) *metricSeries {
	attrs := make([]attribute.KeyValue, len(values))
	pairs := make([]string, len(values))
	for i, value := range values {
		attrs[i] = attribute.String(f.labels[i], value)
		pairs[i] = fmt.Sprintf("%s=%q", f.labels[i], value)
	}
	s := &metricSeries{
		values:   slices.Clone(values),
		orderKey: strings.Join(values, "\x00"),
		set:      attribute.NewSet(attrs...),
	}
	s.opt = metric.WithAttributeSet(s.set)
	if len(pairs) > 0 {
		labels := strings.Join(pairs, ",")
		s.suffix = "{" + labels + "}"
		s.bucketLabels = labels + ","
	}
	s.samplePrefix = f.name + s.suffix + " "
	return s
}

func (f *Family) getOrRegister(values []string) *metricSeries {
	if len(values) != len(f.labels) {
		return nil
	}
	key := makeSeriesKey(values)
	f.mu.RLock()
	s := f.lookup(key)
	f.mu.RUnlock()
	if s != nil {
		return s
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.lookup(key); s != nil {
		return s
	}
	if len(f.ordered) >= f.limit {
		return nil
	}
	s = f.newSeries(values)
	if key.wide != "" {
		f.wide[key.wide] = s
	} else {
		f.short[key.short] = s
	}
	i := sort.Search(len(f.ordered), func(i int) bool {
		entry := f.ordered[i]
		if entry.orderKey == s.orderKey {
			return slices.Compare(entry.values, s.values) >= 0
		}
		return entry.orderKey > s.orderKey
	})
	f.ordered = slices.Insert(f.ordered, i, s)
	return s
}

func (f *Family) add(s *metricSeries, n int64) {
	s.count.Add(n)
	if Enabled() {
		f.exportCounter.Add(context.Background(), n, s.opt)
	}
}

func (f *Family) Add(n int64, values ...string) {
	if f == nil || n < 0 {
		return
	}
	if s := f.getOrRegister(values); s != nil {
		f.add(s, n)
	}
}

func (f *Family) Observe(value float64, values ...string) {
	if f == nil || value < 0 {
		return
	}
	if s := f.getOrRegister(values); s != nil {
		ctx := context.Background()
		f.histogram.Record(ctx, value, s.opt)
		f.exportHistogram.Record(ctx, value, s.opt)
	}
}

func (f *Family) Write(w io.Writer) {
	if f == nil {
		return
	}
	f.mu.RLock()
	series := slices.Clone(f.ordered)
	f.mu.RUnlock()
	if f.bounds == nil {
		f.writeCounter(w, series)
	} else {
		f.writeHistogram(w, series)
	}
}

func (f *Family) writeCounter(w io.Writer, series []*metricSeries) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n", f.name, f.help, f.name)
	if len(series) == 0 && len(f.labels) == 0 {
		fmt.Fprintf(w, "%s 0\n", f.name)
		return
	}
	buf := make([]byte, 0, 128)
	for _, s := range series {
		line := append(buf[:0], s.samplePrefix...)
		line = strconv.AppendInt(line, s.count.Load(), 10)
		buf = append(line, '\n')
		w.Write(buf)
	}
}

func (f *Family) writeHistogram(w io.Writer, series []*metricSeries) {
	var data metricdata.ResourceMetrics
	if err := f.reader.Collect(context.Background(), &data); err != nil {
		return
	}
	points := make(map[attribute.Distinct]metricdata.HistogramDataPoint[float64], len(series))
	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			if hist, ok := m.Data.(metricdata.Histogram[float64]); ok {
				for _, point := range hist.DataPoints {
					points[point.Attributes.Equivalent()] = point
				}
			}
		}
	}
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", f.name, f.help, f.name)
	// Histograms with no observations still expose their established zero series.
	if len(series) == 0 && len(f.labels) == 0 {
		series = []*metricSeries{{}}
	}
	for _, s := range series {
		point := points[s.set.Equivalent()]
		var cumulative uint64
		for i, b := range f.bounds {
			if i < len(point.BucketCounts) {
				cumulative += point.BucketCounts[i]
			}
			fmt.Fprintf(w, "%s_bucket{%sle=%q} %d\n", f.name, s.bucketLabels, formatBound(b), cumulative)
		}
		fmt.Fprintf(w, "%s_bucket{%sle=\"+Inf\"} %d\n%s_sum%s %s\n%s_count%s %d\n", f.name, s.bucketLabels, point.Count, f.name, s.suffix, strconv.FormatFloat(point.Sum, 'g', -1, 64), f.name, s.suffix, point.Count)
	}
}
