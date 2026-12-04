// Package api serves goneko's HTTP endpoints: the health report.
package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/render"
	"github.com/rs/zerolog"

	"goneko/internal/health"
)

// HealthReporter gives the latest health report (*health.Monitor).
type HealthReporter interface {
	Report() health.Report
}

type Server struct {
	Health HealthReporter
	Log    zerolog.Logger
}

func (s *Server) Handler() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(middleware.StripSlashes) // /api/health/ == /api/health
	r.Get("/api/health", s.health)
	return r
}

// GET /api/health — the latest health report: 200 if healthy, 503 if not.
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	rep := s.Health.Report()
	if !rep.Healthy {
		render.Status(r, http.StatusServiceUnavailable)
	}
	render.JSON(w, r, rep)
}
