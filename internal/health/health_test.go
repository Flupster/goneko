package health

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"

	"goneko/internal/metrics"
)

func TestMonitor_ReportsEachCheck(t *testing.T) {
	m := NewMonitor(zerolog.Nop(), time.Minute,
		Check{Name: "good", Run: func(context.Context) error { return nil }},
		Check{Name: "bad", Run: func(context.Context) error { return errors.New("broken") }},
	)
	assert.False(t, m.Report().Healthy, "unhealthy before the first check")

	r := m.Check(context.Background())
	assert.False(t, r.Healthy)
	assert.Equal(t, Result{OK: true}, r.Checks["good"])
	assert.Equal(t, Result{Error: "broken"}, r.Checks["bad"])
	assert.Equal(t, r, m.Report())

	assert.Equal(t, 1.0, testutil.ToFloat64(metrics.HealthCheck.WithLabelValues("good")))
	assert.Equal(t, 0.0, testutil.ToFloat64(metrics.HealthCheck.WithLabelValues("bad")))
	assert.Equal(t, 0.0, testutil.ToFloat64(metrics.Healthy))
}

func TestMonitor_HealthyWhenEveryCheckPasses(t *testing.T) {
	m := NewMonitor(zerolog.Nop(), time.Minute,
		Check{Name: "a", Run: func(context.Context) error { return nil }},
		Check{Name: "b", Run: func(context.Context) error { return nil }},
	)
	assert.True(t, m.Check(context.Background()).Healthy)
}

func TestMonitor_LogsOnlyChanges(t *testing.T) {
	var logs bytes.Buffer
	var err error
	m := NewMonitor(zerolog.New(&logs), time.Minute,
		Check{Name: "scrape", Run: func(context.Context) error { return err }})
	ctx := context.Background()

	m.Check(ctx)
	assert.Empty(t, logs.String(), "nothing to say while healthy")

	err = errors.New("nyaa is down")
	m.Check(ctx)
	m.Check(ctx)
	assert.Equal(t, 1, strings.Count(logs.String(), "health check failing"), "warn once, not every round")
	assert.Contains(t, logs.String(), `"level":"warn","check":"scrape","error":"nyaa is down"`)

	err = nil
	m.Check(ctx)
	assert.Contains(t, logs.String(), `"level":"info","check":"scrape","message":"health check recovered"`)
}

func TestMonitor_TimesOutSlowChecks(t *testing.T) {
	m := NewMonitor(zerolog.Nop(), time.Minute,
		Check{Name: "slow", Run: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }})
	m.timeout = 20 * time.Millisecond
	r := m.Check(context.Background())
	assert.False(t, r.Healthy)
	assert.Contains(t, r.Checks["slow"].Error, "deadline exceeded")
}
