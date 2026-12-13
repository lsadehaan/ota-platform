package observability

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"
)

func TestMetricsHandler(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	shutdown, h, err := Init(context.Background(), "ota-engine", "ota-test", zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	c, _ := otel.Meter("test").Int64Counter("pipeline_stage_messages", metric.WithDescription("test"))
	c.Add(context.Background(), 3, metric.WithAttributes(attribute.String("stage", "ota_engine"), attribute.String("outcome", "forwarded")))

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	body, _ := io.ReadAll(w.Body)
	want := `pipeline_stage_messages_total{instance="ota-test",outcome="forwarded",stage="ota_engine"} 3`
	if !strings.Contains(string(body), want) {
		t.Fatalf("missing %s in\n%s", want, body)
	}
	if strings.Contains(string(body), "otel_scope") || strings.Contains(string(body), "target_info") {
		t.Errorf("scope or target info series in\n%s", body)
	}
}
