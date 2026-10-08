package service

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/seriouscoder43/webshot/internal/config"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestErrorAttribution(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	svc := New(
		ctx,
		config.Defaults(),
		nil,
		nil,
		nil,
		noop.NewTracerProvider().Tracer("test"),
	)
	defer svc.Stop()

	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	defer slog.SetDefault(previous)

	svc.Error(ctx, "crawler", "capture", errors.New("capture failed"))
	var record map[string]any

	if err := json.Unmarshal(output.Bytes(), &record); err != nil {
		t.Fatal(err)
	}

	if record["component"] != "crawler" || record["operation"] != "capture" {
		t.Fatalf("incorrect error attribution: %v", record)
	}

	registry := prometheus.NewRegistry()
	registry.MustRegister(svc.errors)
	metrics, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}

	if len(metrics) != 1 || metrics[0].GetName() != "errors_total" {
		t.Fatalf("incorrect error metrics: %v", metrics)
	}

	metric := metrics[0].GetMetric()[0]
	labels := map[string]string{}

	for _, label := range metric.GetLabel() {
		labels[label.GetName()] = label.GetValue()
	}

	if len(labels) != 2 || labels["component"] != "crawler" || labels["op"] != "capture" || metric.GetCounter().GetValue() != 1 {
		t.Fatalf("incorrect error metric attribution: %v", metric)
	}
}
