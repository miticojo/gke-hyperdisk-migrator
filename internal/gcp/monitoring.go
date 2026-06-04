// SPDX-License-Identifier: Apache-2.0
package gcp

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/miticojo/gke-hyperdisk-migrator/internal/sizing"
)

// alignment60s is the per-series alignment period for rate aggregation.
var alignment60s = durationpb.New(60 * time.Second)

// Metrics queries Cloud Monitoring for observed disk usage to drive sizing
// (docs/design.md §4). Short or empty history yields HasData=false so the
// recommendation falls back to the baseline flagged for manual review.
type Metrics struct {
	project string
	client  *monitoring.MetricClient
}

// retryCall wraps fn with exponential backoff for transient Monitoring errors.
func (m *Metrics) retryCall(ctx context.Context, fn func(context.Context) error) error {
	return retry(ctx, fn)
}

// NewMetrics builds a Cloud Monitoring client for a project.
func NewMetrics(ctx context.Context, project string) (*Metrics, error) {
	c, err := monitoring.NewMetricClient(ctx, clientOptions()...)
	if err != nil {
		return nil, fmt.Errorf("monitoring client: %w", err)
	}
	return &Metrics{project: project, client: c}, nil
}

// Close releases the client.
func (m *Metrics) Close() error {
	if m.client != nil {
		return m.client.Close()
	}
	return nil
}

// ObservedUsage queries read+write ops and throughput for a disk over the
// window and returns peak and p99 across the series. The disk is matched by the
// device_name metric label, which for GKE CSI PD volumes equals the PV/disk
// name. No data points → Observed{HasData: false}.
func (m *Metrics) ObservedUsage(ctx context.Context, diskName string, window time.Duration) (sizing.Observed, error) {
	end := time.Now()
	start := end.Add(-window)

	readOps, err := m.aggregate(ctx, "compute.googleapis.com/instance/disk/read_ops_count", diskName, start, end)
	if err != nil {
		return sizing.Observed{}, err
	}
	writeOps, err := m.aggregate(ctx, "compute.googleapis.com/instance/disk/write_ops_count", diskName, start, end)
	if err != nil {
		return sizing.Observed{}, err
	}
	readBytes, err := m.aggregate(ctx, "compute.googleapis.com/instance/disk/read_bytes_count", diskName, start, end)
	if err != nil {
		return sizing.Observed{}, err
	}
	writeBytes, err := m.aggregate(ctx, "compute.googleapis.com/instance/disk/write_bytes_count", diskName, start, end)
	if err != nil {
		return sizing.Observed{}, err
	}

	ops := sumSeries(readOps, writeOps)
	bytes := sumSeries(readBytes, writeBytes)
	if len(ops) == 0 && len(bytes) == 0 {
		return sizing.Observed{HasData: false}, nil
	}

	peakOps, p99Ops := peakP99(ops)
	peakBytes, p99Bytes := peakP99(bytes)

	return sizing.Observed{
		HasData:             true,
		PeakIOPS:            int64(peakOps),
		P99IOPS:             int64(p99Ops),
		PeakThroughputMiBps: int64(peakBytes / (1024 * 1024)),
		P99ThroughputMiBps:  int64(p99Bytes / (1024 * 1024)),
		Bursty:              isBursty(peakOps, p99Ops),
	}, nil
}

// aggregate fetches a metric for a disk, aligned to per-second rate, and returns
// the per-point values keyed by point end time.
func (m *Metrics) aggregate(ctx context.Context, metricType, diskName string, start, end time.Time) (map[int64]float64, error) {
	var out map[int64]float64
	err := m.retryCall(ctx, func(ctx context.Context) error {
		filter := fmt.Sprintf(`metric.type = %q AND metric.labels.device_name = %q`, metricType, diskName)
		req := &monitoringpb.ListTimeSeriesRequest{
			Name:   "projects/" + m.project,
			Filter: filter,
			Interval: &monitoringpb.TimeInterval{
				StartTime: timestamppb.New(start),
				EndTime:   timestamppb.New(end),
			},
			Aggregation: &monitoringpb.Aggregation{
				AlignmentPeriod:    alignment60s,
				PerSeriesAligner:   monitoringpb.Aggregation_ALIGN_RATE,
				CrossSeriesReducer: monitoringpb.Aggregation_REDUCE_SUM,
			},
			View: monitoringpb.ListTimeSeriesRequest_FULL,
		}
		out = map[int64]float64{}
		it := m.client.ListTimeSeries(ctx, req)
		for {
			ts, err := it.Next()
			if errors.Is(err, iterator.Done) {
				break
			}
			if err != nil {
				return fmt.Errorf("list time series %s: %w", metricType, err)
			}
			for _, pt := range ts.GetPoints() {
				t := pt.GetInterval().GetEndTime().GetSeconds()
				out[t] += pt.GetValue().GetDoubleValue()
			}
		}
		return nil
	})
	return out, err
}

func sumSeries(a, b map[int64]float64) []float64 {
	keys := map[int64]struct{}{}
	for k := range a {
		keys[k] = struct{}{}
	}
	for k := range b {
		keys[k] = struct{}{}
	}
	out := make([]float64, 0, len(keys))
	for k := range keys {
		out = append(out, a[k]+b[k])
	}
	return out
}

func peakP99(vals []float64) (peak, p99 float64) {
	if len(vals) == 0 {
		return 0, 0
	}
	sorted := make([]float64, len(vals))
	copy(sorted, vals)
	sort.Float64s(sorted)
	peak = sorted[len(sorted)-1]
	idx := int(float64(len(sorted)) * 0.99)
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	p99 = sorted[idx]
	return peak, p99
}

// isBursty flags a pattern where the peak greatly exceeds p99, signalling a
// spiky workload where a single sizing number is unreliable (low confidence).
func isBursty(peak, p99 float64) bool {
	if p99 <= 0 {
		return peak > 0
	}
	return peak/p99 > 3.0
}
