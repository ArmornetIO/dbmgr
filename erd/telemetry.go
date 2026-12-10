package erd

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// Same scope and names dbmgr used before the split, so dashboards keep working.
const (
	scope              = "dbmgr"
	spanIntrospect     = "db.model.introspect"
	spanIntrospectPass = "db.model.introspect.pass" // #nosec G101 -- span name, not a credential
	attrIntrospectPass = "db.introspect.pass"       // #nosec G101 -- attribute name, not a credential
	attrSource         = "db.introspect.source"
	attrTableCount     = "db.introspect.table_count"
	// introspectSource is the catalog the queries read, so a query rewrite is
	// one label filter in Grafana/Tempo.
	introspectSource = "pg_catalog"
)

var (
	histOnce sync.Once
	hist     metric.Float64Histogram
)

// histogram records to the global meter provider: Introspect has no Runner and
// so no *Metrics. A registration error leaves it nil and recording is skipped.
func histogram() metric.Float64Histogram {
	histOnce.Do(func() {
		h, err := otel.Meter(scope).Float64Histogram(
			"dbmgr.introspect_duration_ms",
			metric.WithDescription("Wall-clock time per schema-introspection pass (label db.introspect.pass; source label db.introspect.source)"),
			metric.WithUnit("ms"),
		)
		if err == nil {
			hist = h
		}
	})
	return hist
}

// startIntrospectSpan opens the root span; end records the total and closes it.
func startIntrospectSpan(ctx context.Context) (context.Context, trace.Span, func()) {
	ctx, span := otel.Tracer(scope).Start(ctx, spanIntrospect,
		trace.WithAttributes(
			attribute.String("db.system", "postgresql"),
			attribute.String(attrSource, introspectSource),
		),
	)
	start := time.Now()
	return ctx, span, func() {
		record(ctx, "total", start)
		span.End()
	}
}

// timePass wraps one introspection pass in a child span and records its duration.
func timePass(ctx context.Context, pass string, fn func(context.Context) error) error {
	ctx, span := otel.Tracer(scope).Start(ctx, spanIntrospectPass,
		trace.WithAttributes(
			attribute.String(attrIntrospectPass, pass),
			attribute.String(attrSource, introspectSource),
		),
	)
	defer span.End()
	start := time.Now()
	err := fn(ctx)
	record(ctx, pass, start)
	if err != nil {
		span.RecordError(err)
	}
	return err
}

func record(ctx context.Context, pass string, start time.Time) {
	if h := histogram(); h != nil {
		h.Record(ctx, float64(time.Since(start).Microseconds())/1000, metric.WithAttributes(
			attribute.String(attrIntrospectPass, pass),
			attribute.String(attrSource, introspectSource),
		))
	}
}
