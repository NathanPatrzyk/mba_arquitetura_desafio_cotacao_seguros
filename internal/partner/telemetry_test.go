package partner

import (
	"context"
	"strings"
	"testing"

	"github.com/sony/gobreaker/v2"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/GuilhermeOliveira591/mba_arquitetura_desafio_cotacao_seguros/internal/platform"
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
	t.Fatalf("metric %s was not recorded", name)
	return nil
}

func expectCounter(t *testing.T, points []metricdata.DataPoint[int64], want int64, attrs ...attribute.KeyValue) {
	t.Helper()
	set := attribute.NewSet(attrs...)
	for _, point := range points {
		if point.Attributes.Equals(&set) {
			if point.Value != want {
				t.Fatalf("counter %v = %d, want %d", attrs, point.Value, want)
			}
			return
		}
	}
	t.Fatalf("no data point with exactly %v among %d points", attrs, len(points))
}

func transition(partner, from, to string) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("partner", partner),
		attribute.String("from", from),
		attribute.String("to", to),
	}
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

func expectRejectionEvent(t *testing.T, span sdktrace.ReadOnlySpan, partner, state, reason string, personalData ...string) {
	t.Helper()
	events := span.Events()
	if len(events) != 1 || events[0].Name != "circuit_breaker_rejected" {
		t.Fatalf("events = %+v, want a single circuit_breaker_rejected", events)
	}
	got := attribute.NewSet(events[0].Attributes...)
	want := attribute.NewSet(
		attribute.String("partner", partner),
		attribute.String("circuit_breaker.state", state),
		attribute.String("reason", reason),
	)
	if !got.Equals(&want) {
		t.Fatalf("event attributes = %v, want %v", got.ToSlice(), want.ToSlice())
	}
	for _, kv := range events[0].Attributes {
		for _, value := range personalData {
			if strings.Contains(kv.Value.Emit(), value) {
				t.Fatalf("event attribute %s leaks personal data %q", kv.Key, value)
			}
		}
	}
}

func personalRequest() map[string]any {
	return map[string]any{
		"driver":   map[string]any{"document": "12345678900"},
		"vehicle":  map[string]any{"plate": "ABC1D23"},
		"quote_id": "partner-flaky-q-1",
	}
}

func TestProtectedClientCountsTheTransitionToOpenInTheTransitionsMetric(t *testing.T) {
	reader := useGlobalMeterReader(t)
	flaky := platform.Partner{Name: "partner-flaky"}
	slow := platform.Partner{Name: "partner-slow"}
	stub := newStubCaller(alwaysFail(&Error{Partner: "partner-flaky", Status: 503}))
	client := NewProtectedClient(stub, []platform.Partner{flaky, slow})

	callN(client, flaky, breakerMinFailures)

	points := counterPoints(t, reader, "circuit_breaker.transitions")
	if len(points) != 1 {
		t.Fatalf("recorded %d transition series, want 1", len(points))
	}
	expectCounter(t, points, 1, transition("partner-flaky", "closed", "open")...)
}

func TestBreakerSettingsCountsEveryTransitionOfARecoveryCycle(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	transitions, err := provider.Meter("test").Int64Counter("circuit_breaker.transitions")
	if err != nil {
		t.Fatalf("counter: %v", err)
	}

	flaky := platform.Partner{Name: "partner-flaky"}
	stub := newStubCaller(failingCalls(1, 2, 3, 4, 5, 6))
	client, _ := newRecoveringClient(stub, flaky, transitions)

	callN(client, flaky, breakerMinFailures)
	waitForHalfOpen(t, client, "partner-flaky")
	callN(client, flaky, 1)
	waitForHalfOpen(t, client, "partner-flaky")
	callN(client, flaky, breakerProbes)
	expectState(t, client, "partner-flaky", gobreaker.StateClosed)

	points := counterPoints(t, reader, "circuit_breaker.transitions")
	if len(points) != 4 {
		t.Fatalf("recorded %d transition series, want 4", len(points))
	}
	expectCounter(t, points, 1, transition("partner-flaky", "closed", "open")...)
	expectCounter(t, points, 2, transition("partner-flaky", "open", "half-open")...)
	expectCounter(t, points, 1, transition("partner-flaky", "half-open", "open")...)
	expectCounter(t, points, 1, transition("partner-flaky", "half-open", "closed")...)
}

func TestProtectedClientAddsARejectionEventWhileOpenWithoutPersonalData(t *testing.T) {
	flaky := platform.Partner{Name: "partner-flaky"}
	stub := newStubCaller(alwaysFail(&Error{Partner: "partner-flaky", Status: 503}))
	client := NewProtectedClient(stub, []platform.Partner{flaky})
	callN(client, flaky, breakerMinFailures)

	span := recordedSpan(t, func(ctx context.Context) {
		_, _ = client.Quote(ctx, flaky, personalRequest())
	})

	expectRejectionEvent(t, span, "partner-flaky", "open", "open_state", "12345678900", "ABC1D23", "partner-flaky-q-1")
}

func TestProtectedClientAddsARejectionEventWhileHalfOpenWithoutPersonalData(t *testing.T) {
	flaky := platform.Partner{Name: "partner-flaky"}
	client, probes, gate := halfOpenClientWithBlockedProbes(t, flaky)

	span := recordedSpan(t, func(ctx context.Context) {
		_, _ = client.Quote(ctx, flaky, personalRequest())
	})
	close(gate.release)
	probes.Wait()

	expectRejectionEvent(t, span, "partner-flaky", "half-open", "too_many_requests", "12345678900", "ABC1D23", "partner-flaky-q-1")
}

func TestProtectedClientAddsNoEventWhenTheCallGoesThrough(t *testing.T) {
	flaky := platform.Partner{Name: "partner-flaky"}
	stub := newStubCaller(alwaysFail(&Error{Partner: "partner-flaky", Status: 503}))
	client := NewProtectedClient(stub, []platform.Partner{flaky})

	span := recordedSpan(t, func(ctx context.Context) {
		_, _ = client.Quote(ctx, flaky, personalRequest())
	})

	if events := span.Events(); len(events) != 0 {
		t.Fatalf("events = %+v, want none for a call the breaker let through", events)
	}
}
