package telemetry

import (
	"context"
	"fmt"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"golang.org/x/sync/errgroup"

	telemetry "github.com/dagger/otel-go"
)

type timedMetricExporterKey struct{}

// WithTimedMetricExporter installs the route for metrics with explicit measurement times.
func WithTimedMetricExporter(ctx context.Context, export func(context.Context, *metricdata.ResourceMetrics) error) context.Context {
	return context.WithValue(ctx, timedMetricExporterKey{}, export)
}

// TimedMetricExporter returns the route for metrics with explicit measurement times, if configured.
func TimedMetricExporter(ctx context.Context) func(context.Context, *metricdata.ResourceMetrics) error {
	export, _ := ctx.Value(timedMetricExporterKey{}).(func(context.Context, *metricdata.ResourceMetrics) error)
	return export
}

func ReexportMetricsFromPB(ctx context.Context, exps []sdkmetric.Exporter, req *colmetricspb.ExportMetricsServiceRequest) error {
	for _, reqResourceMetrics := range req.GetResourceMetrics() {
		if len(reqResourceMetrics.GetScopeMetrics()) == 0 {
			continue
		}
		var eg errgroup.Group
		for _, exp := range exps {
			eg.Go(func() error {
				resourceMetrics, err := telemetry.ResourceMetricsFromPB(reqResourceMetrics)
				if err != nil {
					return fmt.Errorf("failed to unmarshal resource metrics: %w", err)
				}
				err = exp.Export(ctx, resourceMetrics)
				if err != nil {
					return fmt.Errorf("failed to export resource metrics: %w", err)
				}
				return nil
			})
		}
		if err := eg.Wait(); err != nil {
			return err
		}
	}

	return nil
}
