// goneko scrapes nyaa.si, stores releases in MongoDB, announces new
// releases on IRC and serves a small HTTP API — all in one process.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	flag "github.com/spf13/pflag"
	"github.com/spf13/viper"

	"goneko/internal/announce"
	"goneko/internal/api"
	"goneko/internal/nyaa"
	"goneko/internal/store"
)

// scrapeInterval is the wait before the first nyaa request and between every
// request after that. nyaa bans clients that hit it too often — don't lower it.
const scrapeInterval = 30 * time.Second

func main() {
	dryRun := flag.Bool("dry-run", false, "print announcements to the console instead of sending them to IRC")
	apiAddr := flag.String("api-addr", ":9050", "HTTP API listen address (empty to disable)")
	debug := flag.Bool("debug", false, "enable debug logging")
	flag.Parse()

	level := zerolog.InfoLevel
	if *debug {
		level = zerolog.DebugLevel
	}
	log := newLogger(level)

	if err := run(log, *dryRun, *apiAddr); err != nil {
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

func run(log zerolog.Logger, dryRun bool, apiAddr string) error {
	mainLog := log.With().Str("component", "main").Logger()
	cfg, err := loadConfig()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	mongoURI := cfg.GetString("MONGO_CONNECT")
	if mongoURI == "" {
		return errors.New("MONGO_CONNECT is not set")
	}
	db, err := store.Connect(ctx, mongoURI, log.With().Str("component", "store").Logger())
	if err != nil {
		return err
	}
	defer db.Close(context.Background())

	// IRC (or console in dry-run mode)
	channel := cfg.GetString("IRC_CHANNEL")
	if channel == "" {
		channel = defaultChannel
	}
	var sender announce.Sender
	// ircDone is closed once the IRC client has quit (immediately in dry-run).
	ircDone := make(chan struct{})
	if dryRun {
		mainLog.Info().Msg("dry-run: announcements will be printed, not sent to IRC")
		close(ircDone)
		sender = announce.Console{}
	} else {
		ircCfg := announce.IRCConfig{
			Host:             cfg.GetString("IRC_HOST"),
			Port:             cfg.GetString("IRC_PORT"),
			Nick:             cfg.GetString("IRC_NICK"),
			Password:         cfg.GetString("IRC_PASSWORD"),
			NickServPassword: cfg.GetString("IRC_NICKSERV_PASSWORD"),
			Channel:          channel,
		}
		if ircCfg.Host == "" || ircCfg.Port == "" || ircCfg.Nick == "" {
			return errors.New("IRC_HOST, IRC_PORT and IRC_NICK must be set (or use --dry-run)")
		}
		if _, err := strconv.ParseUint(ircCfg.Port, 10, 16); err != nil {
			return fmt.Errorf("IRC_PORT %q is not a valid port", ircCfg.Port)
		}
		bot := announce.NewIRC(ircCfg, log.With().Str("component", "irc").Logger())
		go func() {
			bot.Run(ctx)
			close(ircDone)
		}()
		sender = bot
	}
	announcer := &announce.Announcer{Sender: sender, Channel: channel, Log: log.With().Str("component", "announce").Logger()}

	announceOnEmptyDB := cfg.GetBool("ANNOUNCE_ON_EMPTY_DB")
	if announceOnEmptyDB {
		mainLog.Info().Msg("ANNOUNCE_ON_EMPTY_DB is on: with an empty database, every release on the page will be announced")
	}

	// HTTP API
	if apiAddr != "" {
		apiLog := log.With().Str("component", "api").Logger()
		srv := &http.Server{
			Addr:              apiAddr,
			Handler:           (&api.Server{Store: db, Log: apiLog}).Handler(),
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

	scrapeLog := log.With().Str("component", "scraper").Logger()
	s := &scraper{log: scrapeLog, db: db, ann: announcer, announceOnEmptyDB: announceOnEmptyDB}
	s.loop(ctx, nyaa.NewClient(scrapeLog))

	mainLog.Info().Msg("shutting down")
	// Let the IRC client send QUIT and close cleanly before we exit.
	select {
	case <-ircDone:
	case <-time.After(5 * time.Second):
		mainLog.Warn().Msg("irc didn't quit within 5s, exiting anyway")
	}
	return nil
}

// releaseStore is what the scraper needs from the database (*store.Store).
type releaseStore interface {
	IsEmpty(ctx context.Context) (bool, error)
	Upsert(ctx context.Context, r nyaa.Release) (isNew bool, err error)
}

// releaseAnnouncer is what the scraper needs to announce (*announce.Announcer).
type releaseAnnouncer interface {
	Release(r nyaa.Release) error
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
}

// loop waits scrapeInterval, scrapes, and repeats. The wait always happens
// before each request (including the first), and errors don't trigger
// retries, so requests are never closer than scrapeInterval apart.
func (s *scraper) loop(ctx context.Context, client *nyaa.Client) {
	for {
		s.log.Debug().Dur("wait", scrapeInterval).Msg("waiting before next scrape")
		select {
		case <-ctx.Done():
			return
		case <-time.After(scrapeInterval):
		}

		s.log.Info().Msg("scraping nyaa list")
		releases, err := client.FetchList(ctx, 0)
		if err != nil {
			s.log.Error().Err(err).Msg("scrape failed")
			continue
		}
		s.process(ctx, releases)
	}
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
	empty, err := s.db.IsEmpty(ctx)
	if err != nil {
		s.log.Error().Err(err).Msg("couldn't check whether the database is empty, announcing as normal")
	} else if empty && len(releases) > 0 {
		if s.announceOnEmptyDB {
			s.log.Warn().Int("releases", len(releases)).
				Msg("database is empty: announcing every release on the page (ANNOUNCE_ON_EMPTY_DB=true)")
		} else {
			announce = false
			s.log.Warn().Int("releases", len(releases)).
				Msg("database is empty (first run, or it lost its data): saving this page without announcing it; set ANNOUNCE_ON_EMPTY_DB=true to announce anyway")
		}
	}

	newCount, announced := 0, 0
	// Oldest first, so announcements come out in publish order.
	for i := len(releases) - 1; i >= 0; i-- {
		r := releases[i]
		isNew, err := s.db.Upsert(ctx, r)
		if err != nil {
			s.log.Error().Err(err).Int64("id", r.ID).Msg("save release")
			continue
		}
		if !isNew {
			continue
		}
		newCount++
		if !announce {
			s.log.Debug().Int64("id", r.ID).Str("title", r.Title).Msg("new release saved without announcing")
			continue
		}
		s.log.Info().Int64("id", r.ID).Str("title", r.Title).Msg("new release")
		if err := s.ann.Release(r); err != nil {
			s.log.Error().Err(err).Int64("id", r.ID).Msg("announce release")
			continue
		}
		announced++
	}
	s.log.Info().Int("count", len(releases)).Int("new", newCount).Int("announced", announced).
		Msg("finished processing nyaa list")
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
