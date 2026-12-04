// Package health runs goneko's health checks in the background, logs when
// one starts failing or recovers, and keeps the latest report for
// GET /api/health (and through it, Docker's HEALTHCHECK).
package health

import (
	"context"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"goneko/internal/metrics"
)

// Check is one named thing that has to work: it returns nil while healthy.
type Check struct {
	Name string
	Run  func(ctx context.Context) error
}

// Result is one check's outcome in a Report.
type Result struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// Report is the outcome of the latest round of checks.
type Report struct {
	Healthy bool              `json:"healthy"`
	Checked time.Time         `json:"checked"`
	Checks  map[string]Result `json:"checks"`
}

// Monitor runs its checks every interval.
type Monitor struct {
	checks   []Check
	interval time.Duration
	timeout  time.Duration // per check
	log      zerolog.Logger

	mu     sync.RWMutex
	report Report
	failed map[string]bool // check name -> failing in the last round (for logging changes)
}

func NewMonitor(log zerolog.Logger, interval time.Duration, checks ...Check) *Monitor {
	return &Monitor{
		checks:   checks,
		interval: interval,
		timeout:  5 * time.Second,
		log:      log,
		report:   Report{Checks: map[string]Result{}},
		failed:   map[string]bool{},
	}
}

// Run checks every interval until ctx is cancelled. Call Check once first
// so a report exists from the start.
func (m *Monitor) Run(ctx context.Context) {
	t := time.NewTicker(m.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.Check(ctx)
		}
	}
}

// Check runs every check now, stores the report and logs each check that
// started failing (warn) or recovered (info) since the last round.
func (m *Monitor) Check(ctx context.Context) Report {
	r := Report{Healthy: true, Checked: time.Now().UTC(), Checks: map[string]Result{}}
	for _, c := range m.checks {
		cctx, cancel := context.WithTimeout(ctx, m.timeout)
		err := c.Run(cctx)
		cancel()
		if err != nil {
			r.Healthy = false
			r.Checks[c.Name] = Result{Error: err.Error()}
		} else {
			r.Checks[c.Name] = Result{OK: true}
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.checks {
		res := r.Checks[c.Name]
		metrics.HealthCheck.WithLabelValues(c.Name).Set(boolFloat(res.OK))
		switch {
		case !res.OK && !m.failed[c.Name]:
			m.log.Warn().Str("check", c.Name).Str("error", res.Error).Msg("health check failing")
		case res.OK && m.failed[c.Name]:
			m.log.Info().Str("check", c.Name).Msg("health check recovered")
		}
		m.failed[c.Name] = !res.OK
	}
	metrics.Healthy.Set(boolFloat(r.Healthy))
	m.report = r
	return r
}

func boolFloat(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// Report returns the latest report. Before the first Check it's unhealthy,
// with no checks.
func (m *Monitor) Report() Report {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.report
}
