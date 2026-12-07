package daggercmd

import (
	"context"

	"github.com/dagger/dagger/core/dagaddress"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func traceArtifactList(ctx context.Context, items []listedArtifact) {
	for _, item := range items {
		_, span := startArtifactListSpan(ctx, item.URI, item.URI)
		span.End()
	}
}

func traceArtifactMatrices(ctx context.Context, groups []listedMatrix, expanded bool) {
	for _, group := range groups {
		ctx, matrix := startArtifactListSpan(ctx, group.Name, group.selection)
		if expanded {
			for _, item := range group.items {
				if item.URI == group.link {
					continue
				}
				_, span := startArtifactListSpan(ctx, dagaddress.SpanLabel(item.URI), item.URI)
				span.End()
			}
		}
		matrix.End()
	}
}

func startArtifactListSpan(ctx context.Context, label, uri string) (context.Context, trace.Span) {
	attrs := []attribute.KeyValue{attribute.Bool("dagger.io/artifact.listed", true)}
	if uri != "" {
		attrs = append(attrs, attribute.String("dagger.io/artifact.uri", uri))
	}
	return Tracer().Start(ctx, label, telemetry.Reveal(), trace.WithAttributes(attrs...))
}
