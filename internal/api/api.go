// Package api serves the read-only release HTTP API.
package api

import (
	"context"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/render"
	"github.com/rs/cors"
	"github.com/rs/zerolog"

	"goneko/internal/nyaa"
)

// latestLimit is how many releases GET /api/release returns.
const latestLimit = 100

// Releases is the storage the API reads from (*store.Store in production).
type Releases interface {
	Latest(ctx context.Context, n int64) ([]nyaa.Release, error)
	Get(ctx context.Context, id int64) (*nyaa.Release, error)
}

type Server struct {
	Store Releases
	Log   zerolog.Logger
}

func (s *Server) Handler() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(middleware.StripSlashes) // /api/release/ == /api/release
	r.Use(cors.New(cors.Options{
		AllowedOrigins: []string{"*"},
		AllowedMethods: []string{http.MethodGet},
	}).Handler)

	r.Route("/api/release", func(r chi.Router) {
		r.Get("/", s.latest)
		r.Get("/{id}", s.release)
	})
	return r
}

// GET /api/release — the newest releases, highest id first.
func (s *Server) latest(w http.ResponseWriter, r *http.Request) {
	releases, err := s.Store.Latest(r.Context(), latestLimit)
	if err != nil {
		s.Log.Error().Err(err).Msg("list latest releases")
		writeError(w, r, http.StatusInternalServerError, "internal error")
		return
	}
	render.JSON(w, r, releases)
}

// GET /api/release/{id}
func (s *Server) release(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id < 1 {
		writeError(w, r, http.StatusBadRequest, "id must be a positive integer")
		return
	}
	rel, err := s.Store.Get(r.Context(), id)
	if err != nil {
		s.Log.Error().Err(err).Int64("id", id).Msg("get release")
		writeError(w, r, http.StatusInternalServerError, "internal error")
		return
	}
	if rel == nil {
		writeError(w, r, http.StatusNotFound, "release not found")
		return
	}
	render.JSON(w, r, rel)
}

func writeError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	render.Status(r, status)
	render.JSON(w, r, map[string]string{"error": msg})
}
