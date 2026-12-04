// goneko scrapes nyaa.si, stores releases in MongoDB, announces new
// releases on IRC and serves its health over HTTP — all in one process.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	flag "github.com/spf13/pflag"
	"github.com/spf13/viper"
	// Built-in CA certificates, used only when the system has none (e.g. a
	// bare debian-slim or scratch image), so HTTPS to nyaa.si always works.
	_ "golang.org/x/crypto/x509roots/fallback"

	"goneko/internal/announce"
	"goneko/internal/api"
	"goneko/internal/health"
	"goneko/internal/metrics"
	"goneko/internal/nyaa"
	"goneko/internal/store"
)

// version is set at build time for releases (-ldflags "-X main.version=v1.2.3").
var version = "dev"

// fullVersion is the release version, or for local builds "dev" plus the
// commit Go recorded in the binary (with "-dirty" for uncommitted changes).
func fullVersion() string {
	if version != "dev" {
		return version
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return version
	}
	var rev string
	dirty := false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		return version
	}
	if len(rev) > 7 {
		rev = rev[:7]
	}
	if dirty {
		rev += "-dirty"
	}
	return version + "-" + rev
}

// scrapeInterval is the wait before the first nyaa request and between every
// request after that. nyaa bans clients that hit it too often — don't lower it.
const scrapeInterval = 30 * time.Second

// Health thresholds. The checks run every healthInterval; Docker's
// HEALTHCHECK (see the Dockerfile) reads the result through /api/health.
const (
	healthInterval = 30 * time.Second
	// No successful scrape for this long (10 attempts) is unhealthy.
	scrapeStaleAfter = 5 * time.Minute
	// Disconnected from IRC for this long is unhealthy. Reconnects normally
	// take seconds; this leaves room for a server restart.
	ircDownAfter = 3 * time.Minute
)

func main() {
	apiAddr := flag.String("api-addr", ":9050", "HTTP listen address for /api/health (empty to disable)")
	debug := flag.Bool("debug", false, "enable debug logging")
	showVersion := flag.Bool("version", false, "print the version and exit")
	healthcheck := flag.Bool("healthcheck", false,
		"ask the running goneko's /api/health (at --api-addr) whether it's healthy; exits 0 if so (Docker's HEALTHCHECK)")
	flag.Parse()

	if *showVersion {
		fmt.Println("goneko", fullVersion())
		return
	}
	if *healthcheck {
		os.Exit(runHealthcheck(*apiAddr, os.Stdout))
	}

	level := zerolog.InfoLevel
	if *debug {
		level = zerolog.DebugLevel
	}
	log := newLogger(level)
	log.Info().Str("component", "main").Str("version", fullVersion()).Msg("starting goneko")
	metrics.SetBuildInfo(fullVersion())

	if err := run(log, *apiAddr); err != nil {
		log.Error().Str("component", "main").Err(err).Msg("fatal")
		os.Exit(1)
	}
}

// loadConfig reads ./.env if present. Real environment variables take
// precedence over the file.
func loadConfig() (*viper.Viper, error) {
	v := viper.New()
	v.SetConfigFile(".env")
	v.SetConfigType("env")
	v.AutomaticEnv()
	if err := v.ReadInConfig(); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read .env: %w", err)
	}
	return v, nil
}

// defaultChannel is where announcements go unless IRC_CHANNEL says otherwise.
const defaultChannel = "#nyaannounce"

func run(log zerolog.Logger, apiAddr string) error {
	mainLog := log.With().Str("component", "main").Logger()
	cfg, err := loadConfig()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ircCfg, err := ircConfig(cfg)
	if err != nil {
		return err
	}
	if ircCfg.TLS == nil && ircCfg.Password+ircCfg.NickServPassword != "" && isRemote(ircCfg.Host) {
		mainLog.Warn().Str("host", ircCfg.Host).
			Msg("IRC passwords go to a remote host unencrypted: set IRC_TLS=true (see README)")
	}
	channel := ircCfg.Channels[0]

	mongoURI := cfg.GetString("MONGO_CONNECT")
	if mongoURI == "" {
		return errors.New("MONGO_CONNECT is not set")
	}
	db, err := store.Connect(ctx, mongoURI, log.With().Str("component", "store").Logger())
	if err != nil {
		return err
	}
	defer db.Close(context.Background())

	// IRC. To try the bot without touching a real network, run it against
	// the local Rizon-like dev network (docker-compose.dev.yml).
	bot := announce.NewIRC(ircCfg, log.With().Str("component", "irc").Logger())
	metrics.RegisterIRC(bot.Connected, bot.QueueLen)
	// ircDone is closed once the IRC client has quit.
	ircDone := make(chan struct{})
	go func() {
		bot.Run(ctx)
		close(ircDone)
	}()
	announcer := &announce.Announcer{Sender: bot, Channel: channel, Log: log.With().Str("component", "announce").Logger()}

	announceOnEmptyDB := cfg.GetBool("ANNOUNCE_ON_EMPTY_DB")
	if announceOnEmptyDB {
		mainLog.Info().Msg("ANNOUNCE_ON_EMPTY_DB is on: with an empty database, every release on the page will be announced")
	}

	scrapeLog := log.With().Str("component", "scraper").Logger()
	s := &scraper{log: scrapeLog, db: db, ann: announcer, announceOnEmptyDB: announceOnEmptyDB,
		started: time.Now(), staleAfter: scrapeStaleAfter}

	// Health: logs a warning when a check starts failing, and feeds
	// /api/health. Checked once now so there's a report from the start.
	monitor := health.NewMonitor(log.With().Str("component", "health").Logger(), healthInterval,
		health.Check{Name: "scrape", Run: s.health},
		health.Check{Name: "irc", Run: func(context.Context) error {
			if d := bot.DisconnectedFor(); d > ircDownAfter {
				return fmt.Errorf("disconnected from IRC for %s", d.Round(time.Second))
			}
			return nil
		}},
		health.Check{Name: "mongo", Run: db.Ping},
	)
	monitor.Check(ctx)
	go monitor.Run(ctx)
	s.countStored(ctx)

	// HTTP: /api/health and /metrics
	if apiAddr != "" {
		apiLog := log.With().Str("component", "api").Logger()
		srv := &http.Server{
			Addr:              apiAddr,
			Handler:           (&api.Server{Health: monitor}).Handler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			apiLog.Info().Str("addr", apiAddr).Msg("api listening")
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				apiLog.Error().Err(err).Msg("api server failed")
				stop()
			}
		}()
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutdownCtx)
		}()
	}

	s.loop(ctx, nyaa.NewClient(scrapeLog, fullVersion()))

	mainLog.Info().Msg("shutting down")
	// Let the IRC client send what's still queued (up to
	// announce.FlushTimeout), then QUIT and close cleanly before we exit.
	const ircQuitWait = announce.FlushTimeout + 3*time.Second
	select {
	case <-ircDone:
	case <-time.After(ircQuitWait):
		mainLog.Warn().Dur("waited", ircQuitWait).Msg("irc didn't quit in time, exiting anyway")
	}
	return nil
}

// maxSaveFailures is how many releases in a row may fail to save before
// process gives up on the rest of the page.
const maxSaveFailures = 3

// ircConfig reads the IRC settings from the environment (or .env).
func ircConfig(cfg *viper.Viper) (announce.IRCConfig, error) {
	channel := cfg.GetString("IRC_CHANNEL")
	if channel == "" {
		channel = defaultChannel
	}
	c := announce.IRCConfig{
		Host:             cfg.GetString("IRC_HOST"),
		Port:             cfg.GetString("IRC_PORT"),
		Nick:             cfg.GetString("IRC_NICK"),
		Password:         cfg.GetString("IRC_PASSWORD"),
		NickServPassword: cfg.GetString("IRC_NICKSERV_PASSWORD"),
		// Every channel we post to: the announcements and #subsplease.
		Channels: []string{channel, announce.SubsPleaseChannel},
	}
	if c.Host == "" || c.Port == "" || c.Nick == "" {
		return c, errors.New("IRC_HOST, IRC_PORT and IRC_NICK must be set")
	}
	if _, err := strconv.ParseUint(c.Port, 10, 16); err != nil {
		return c, fmt.Errorf("IRC_PORT %q is not a valid port", c.Port)
	}

	fingerprint := cfg.GetString("IRC_TLS_FINGERPRINT")
	if !cfg.GetBool("IRC_TLS") {
		if fingerprint != "" {
			return c, errors.New("IRC_TLS_FINGERPRINT is set but IRC_TLS isn't: set IRC_TLS=true")
		}
		return c, nil
	}
	tlsCfg, err := announce.TLSConfig(c.Host, fingerprint)
	if err != nil {
		return c, fmt.Errorf("IRC_TLS_FINGERPRINT: %w", err)
	}
	c.TLS = tlsCfg
	return c, nil
}

// isRemote reports whether host is probably another machine reached over
// the internet: not loopback or a private address, and not a single-label
// name like a Docker service ("plexus") or "localhost".
func isRemote(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return !ip.IsLoopback() && !ip.IsPrivate()
	}
	return strings.Contains(host, ".")
}

// releaseStore is what the scraper needs from the database (*store.Store).
type releaseStore interface {
	IsEmpty(ctx context.Context) (bool, error)
	Upsert(ctx context.Context, r nyaa.Release) (isNew bool, err error)
	Count(ctx context.Context) (int64, error)
}

// releaseAnnouncer is what the scraper needs to announce (*announce.Announcer).
type releaseAnnouncer interface {
	Release(r nyaa.Release) error
}

// pageFetcher fetches a page of the nyaa listing (*nyaa.Client).
type pageFetcher interface {
	FetchList(ctx context.Context, page int) ([]nyaa.Release, error)
}

type scraper struct {
	log zerolog.Logger
	db  releaseStore
	ann releaseAnnouncer
	// announceOnEmptyDB (ANNOUNCE_ON_EMPTY_DB): announce every release even
	// when the database is empty. Off in production, where an empty database
	// means a first run or lost data, and announcing would flood the channel
	// with the whole page.
	announceOnEmptyDB bool

	// For the health check: scraping is unhealthy once there's been no
	// successful scrape for staleAfter (counting from started).
	started    time.Time
	staleAfter time.Duration
	mu         sync.Mutex
	lastOK     time.Time // last successful scrape
	lastErr    error     // why the last scrape failed, nil if it didn't

	// counted is set once goneko_releases_stored has the collection's size;
	// from then on it's kept up to date by adding each new release.
	counted bool
}

// countStored sets goneko_releases_stored to the number of stored releases,
// if that hasn't been done yet. Each new release then adds one.
func (s *scraper) countStored(ctx context.Context) {
	if s.counted {
		return
	}
	n, err := s.db.Count(ctx)
	if err != nil {
		s.log.Warn().Err(err).Msg("couldn't count stored releases, will try again next scrape")
		return
	}
	metrics.ReleasesStored.Set(float64(n))
	s.counted = true
}

// loop waits scrapeInterval, scrapes, and repeats. The wait always happens
// before each request (including the first), and errors don't trigger
// retries, so requests are never closer than scrapeInterval apart.
func (s *scraper) loop(ctx context.Context, client pageFetcher) {
	for {
		s.log.Debug().Dur("wait", scrapeInterval).Msg("waiting before next scrape")
		select {
		case <-ctx.Done():
			return
		case <-time.After(scrapeInterval):
		}
		s.scrape(ctx, client)
	}
}

// scrape fetches the front page and processes it, recording the outcome
// for the health check.
func (s *scraper) scrape(ctx context.Context, client pageFetcher) {
	s.log.Info().Msg("scraping nyaa list")
	start := time.Now()
	releases, err := client.FetchList(ctx, 0)
	if err != nil && ctx.Err() != nil {
		return // shutting down
	}
	metrics.ScrapeDuration.Observe(time.Since(start).Seconds())
	if err != nil {
		metrics.Scrapes.WithLabelValues("error").Inc()
		s.log.Error().Err(err).Msg("scrape failed")
		s.record(err)
		return
	}
	if len(releases) == 0 {
		// The front page always lists ~75 releases, so an empty parse means
		// nyaa sent something else (an error or block page) or its layout
		// changed and the parser no longer matches.
		metrics.Scrapes.WithLabelValues("empty").Inc()
		err := errors.New("nyaa page had no releases: blocked, or the page layout changed?")
		s.log.Warn().Msg(err.Error())
		s.record(err)
		return
	}
	metrics.Scrapes.WithLabelValues("ok").Inc()
	metrics.LastScrapeSuccess.SetToCurrentTime()
	metrics.ScrapeReleases.Set(float64(len(releases)))
	s.record(nil)
	s.process(ctx, releases)
}

func (s *scraper) record(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastErr = err
	if err == nil {
		s.lastOK = time.Now()
	}
}

// health is the "scrape" health check: failing once there's been no
// successful scrape for staleAfter.
func (s *scraper) health(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	last, what := s.lastOK, "no successful scrape"
	if last.IsZero() {
		last, what = s.started, "no successful scrape since startup"
	}
	since := time.Since(last)
	if since <= s.staleAfter {
		return nil
	}
	if s.lastErr != nil {
		return fmt.Errorf("%s for %s (last error: %v)", what, since.Round(time.Second), s.lastErr)
	}
	return fmt.Errorf("%s for %s", what, since.Round(time.Second))
}

// process stores a scraped page and announces the releases that are new.
//
// If the database is empty (the first run, or Mongo came back without its
// data), every release on the page looks new. Rather than flood the channel
// with ~75 announcements, the page is saved without announcing it, and
// announcing carries on as normal from the next scrape. ANNOUNCE_ON_EMPTY_DB
// turns that off (handy in development).
func (s *scraper) process(ctx context.Context, releases []nyaa.Release) {
	announce := true
	s.countStored(ctx)
	empty, err := s.db.IsEmpty(ctx)
	wasEmpty := err == nil && empty
	if wasEmpty {
		// Whatever was counted before is gone (Mongo lost its data).
		metrics.ReleasesStored.Set(0)
		s.counted = true
	}
	if err != nil {
		s.log.Error().Err(err).Msg("couldn't check whether the database is empty, announcing as normal")
	} else if wasEmpty && len(releases) > 0 {
		if s.announceOnEmptyDB {
			s.log.Warn().Int("releases", len(releases)).
				Msg("database is empty: announcing every release on the page (ANNOUNCE_ON_EMPTY_DB=true)")
		} else {
			announce = false
			s.log.Warn().Int("releases", len(releases)).
				Msg("database is empty (first run, or it lost its data): saving this page without announcing it; set ANNOUNCE_ON_EMPTY_DB=true to announce anyway")
		}
	}

	newCount, announced, failures := 0, 0, 0
	// Oldest first, so announcements come out in publish order.
	for i := len(releases) - 1; i >= 0; i-- {
		if ctx.Err() != nil {
			// Shutting down. What isn't saved yet is still new next time.
			s.log.Debug().Int("left", i+1).Msg("shutting down mid-page")
			break
		}
		r := releases[i]
		isNew, err := s.db.Upsert(ctx, r)
		if err != nil {
			s.log.Error().Err(err).Int64("id", r.ID).Msg("save release")
			if failures++; failures >= maxSaveFailures {
				// Mongo is down, most likely: don't spend a timeout on every
				// release. The rest aren't saved, so the next scrape that
				// can save them still finds them new and announces them.
				s.log.Error().Int("left", i).Msg("saving keeps failing, leaving the rest of the page for the next scrape")
				break
			}
			continue
		}
		failures = 0
		if !isNew {
			continue
		}
		newCount++
		if s.counted {
			metrics.ReleasesStored.Inc()
		}
		if !wasEmpty { // a first page isn't new releases, just ones we hadn't stored
			metrics.NewReleases.WithLabelValues(r.Category, r.Kind()).Inc()
		}
		if !announce {
			s.log.Debug().Int64("id", r.ID).Str("title", r.Title).Msg("new release saved without announcing")
			continue
		}
		// A first page's releases are hours old: that's not how long we
		// took to see them.
		if !wasEmpty && !r.PubDate.IsZero() {
			// Clamped: our clock running behind nyaa's would make it negative.
			metrics.DetectDelay.Observe(max(0, time.Since(r.PubDate).Seconds()))
		}
		s.log.Info().Int64("id", r.ID).Str("title", r.Title).Msg("new release")
		if err := s.ann.Release(r); err != nil {
			s.log.Error().Err(err).Int64("id", r.ID).Msg("announce release")
			continue
		}
		announced++
	}
	if !wasEmpty && len(releases) > 0 && newCount == len(releases) {
		// Nothing on the page was already stored, so more than a page of
		// releases came out since the last scrape and some were never seen.
		metrics.PagesAllNew.Inc()
		s.log.Warn().Int("new", newCount).Msg("every release on the page was new: releases since the last scrape were probably missed")
	}
	s.log.Info().Int("count", len(releases)).Int("new", newCount).Int("announced", announced).
		Msg("finished processing nyaa list")
}

// runHealthcheck asks a running goneko's /api/health whether it's healthy,
// prints the report, and returns the exit code: 0 if healthy, 1 if not.
// apiAddr is the --api-addr it listens on; a missing or wildcard host
// means this machine (inside its container, for Docker's HEALTHCHECK).
func runHealthcheck(apiAddr string, out io.Writer) int {
	if apiAddr == "" {
		fmt.Fprintln(out, "the API is disabled (--api-addr is empty), so there's no health endpoint")
		return 1
	}
	host, port, err := net.SplitHostPort(apiAddr)
	if err != nil {
		fmt.Fprintf(out, "bad --api-addr %q: %v\n", apiAddr, err)
		return 1
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	url := "http://" + net.JoinHostPort(host, port) + "/api/health"
	res, err := (&http.Client{Timeout: 5 * time.Second}).Get(url)
	if err != nil {
		fmt.Fprintf(out, "GET %s: %v\n", url, err)
		return 1
	}
	defer res.Body.Close()
	_, _ = io.Copy(out, res.Body)
	if res.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

// newLogger writes human-readable output to a terminal and JSON otherwise
// (e.g. under systemd/docker), like pino did.
func newLogger(level zerolog.Level) zerolog.Logger {
	zerolog.SetGlobalLevel(level)
	var w io.Writer = os.Stderr
	if fi, err := os.Stderr.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		w = zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: time.DateTime}
	}
	return zerolog.New(w).With().Timestamp().Logger()
}
