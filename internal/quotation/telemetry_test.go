package quotation

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/GuilhermeOliveira591/mba_arquitetura_desafio_cotacao_seguros/internal/partner"
)

func useGlobalMeterReader(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
		_ = provider.Shutdown(context.Background())
	})
	return reader
}

func counterPoints(t *testing.T, reader *sdkmetric.ManualReader, name string) []metricdata.DataPoint[int64] {
	t.Helper()
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &collected); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != name {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s is %T, want an int64 counter", name, m.Data)
			}
			return sum.DataPoints
		}
	}
	return nil
}

func expectCounter(t *testing.T, points []metricdata.DataPoint[int64], want int64, tenant, partnerName string) {
	t.Helper()
	set := attribute.NewSet(attribute.String("tenant_id", tenant), attribute.String("partner", partnerName))
	for _, point := range points {
		if point.Attributes.Equals(&set) {
			if point.Value != want {
				t.Fatalf("counter for %s/%s = %d, want %d", tenant, partnerName, point.Value, want)
			}
			return
		}
	}
	t.Fatalf("no data point with exactly tenant_id=%s partner=%s among %d points", tenant, partnerName, len(points))
}

func recordedSpan(t *testing.T, call func(ctx context.Context)) sdktrace.ReadOnlySpan {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	ctx, span := provider.Tracer("test").Start(context.Background(), "quote")
	call(ctx)
	span.End()

	ended := recorder.Ended()
	if len(ended) != 1 {
		t.Fatalf("recorded %d spans, want 1", len(ended))
	}
	return ended[0]
}

func TestCacheCountsHitsAndMissesPerTenantAndPartner(t *testing.T) {
	reader := useGlobalMeterReader(t)
	clock := &fixedClock{t: time.Unix(1_700_000_000, 0)}
	cache := newTestCache(t, newMemStore(), clock)
	ctx := context.Background()

	cache.Set(ctx, "corretora-a", "partner-slow", cacheTestRequest(), partner.Quote{Partner: "partner-slow", QuoteID: "partner-slow-abc"})

	cache.Get(ctx, "corretora-a", "partner-slow", cacheTestRequest())
	cache.Get(ctx, "corretora-a", "partner-slow", cacheTestRequest())
	cache.Get(ctx, "corretora-b", "partner-slow", cacheTestRequest())
	cache.Get(ctx, "corretora-a", "partner-flaky", cacheTestRequest())

	hits := counterPoints(t, reader, "cache.hits")
	if len(hits) != 1 {
		t.Fatalf("recorded %d hit series, want 1", len(hits))
	}
	expectCounter(t, hits, 2, "corretora-a", "partner-slow")

	misses := counterPoints(t, reader, "cache.misses")
	if len(misses) != 2 {
		t.Fatalf("recorded %d miss series, want 2", len(misses))
	}
	expectCounter(t, misses, 1, "corretora-b", "partner-slow")
	expectCounter(t, misses, 1, "corretora-a", "partner-flaky")
}

func TestCacheCountsAMissWhenTheEntryExpiredOrTheStoreIsDown(t *testing.T) {
	reader := useGlobalMeterReader(t)
	clock := &fixedClock{t: time.Unix(1_700_000_000, 0)}
	store := newMemStore()
	cache := newTestCache(t, store, clock)
	ctx := context.Background()

	cache.Set(ctx, "corretora-a", "partner-slow", cacheTestRequest(), partner.Quote{Partner: "partner-slow"})
	clock.Advance(CacheTTL)
	cache.Get(ctx, "corretora-a", "partner-slow", cacheTestRequest())

	store.failGet = true
	cache.Get(ctx, "corretora-a", "partner-slow", cacheTestRequest())

	if hits := counterPoints(t, reader, "cache.hits"); len(hits) != 0 {
		t.Fatalf("recorded %d hit series, want none", len(hits))
	}
	expectCounter(t, counterPoints(t, reader, "cache.misses"), 2, "corretora-a", "partner-slow")
}

func TestCacheHitAddsASpanEventWithoutPersonalData(t *testing.T) {
	clock := &fixedClock{t: time.Unix(1_700_000_000, 0)}
	cache := newTestCache(t, newMemStore(), clock)
	request := cacheTestRequest()
	stored := partner.Quote{Partner: "partner-slow", QuoteID: "partner-slow-abc", PremiumCents: 84210}
	cache.Set(context.Background(), "corretora-a", "partner-slow", request, stored)

	span := recordedSpan(t, func(ctx context.Context) {
		if _, ok := cache.Get(ctx, "corretora-a", "partner-slow", request); !ok {
			t.Fatal("expected a cache hit")
		}
	})

	events := span.Events()
	if len(events) != 1 || events[0].Name != "cache_hit" {
		t.Fatalf("events = %+v, want a single cache_hit", events)
	}
	got := attribute.NewSet(events[0].Attributes...)
	want := attribute.NewSet(attribute.String("partner", "partner-slow"))
	if !got.Equals(&want) {
		t.Fatalf("event attributes = %v, want %v", got.ToSlice(), want.ToSlice())
	}
	for _, kv := range events[0].Attributes {
		for _, value := range []string{request.Driver.Document, request.Vehicle.Plate, stored.QuoteID} {
			if strings.Contains(kv.Value.Emit(), value) {
				t.Fatalf("event attribute %s leaks personal data %q", kv.Key, value)
			}
		}
	}
}

func TestCacheMissAddsNoSpanEvent(t *testing.T) {
	clock := &fixedClock{t: time.Unix(1_700_000_000, 0)}
	cache := newTestCache(t, newMemStore(), clock)

	span := recordedSpan(t, func(ctx context.Context) {
		cache.Get(ctx, "corretora-a", "partner-slow", cacheTestRequest())
	})

	if events := span.Events(); len(events) != 0 {
		t.Fatalf("events = %+v, want none on a cache miss", events)
	}
}
