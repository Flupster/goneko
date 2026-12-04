// Package metrics defines goneko's Prometheus metrics, served at /metrics.
// Everything is prefixed goneko_; the default Go runtime (go_*) and process
// (process_*) metrics are served alongside. The README lists them all.
//
// Keep label values bounded: categories, check names, IRC targets and
// numerics are small fixed sets, never titles or ids.
package metrics

import (
	"runtime"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const ns = "goneko"

var (
	BuildInfo = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: ns, Name: "build_info",
		Help: "Always 1, labelled with the running version and Go version.",
	}, []string{"version", "goversion"})

	// Scraping

	Scrapes = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "scrapes_total",
		Help: "Scrapes of the nyaa front page, by result: ok, error (the request or parse failed) or empty (a page with no releases: blocked, or the layout changed).",
	}, []string{"result"})
	ScrapeDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Namespace: ns, Name: "scrape_duration_seconds",
		Help:    "How long fetching and parsing the nyaa page took, failed scrapes included.",
		Buckets: []float64{.1, .25, .5, 1, 2, 5, 10, 30},
	})
	LastScrapeSuccess = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: ns, Name: "last_successful_scrape_timestamp_seconds",
		Help: "Unix time of the last scrape that found releases (0 before the first).",
	})
	ScrapeReleases = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: ns, Name: "scrape_releases",
		Help: "Releases on the page in the last successful scrape (normally 75).",
	})
	NyaaResponses = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "nyaa_responses_total",
		Help: "Responses from nyaa by HTTP status code; code=\"error\" when there was no response (DNS, timeout, connection refused...).",
	}, []string{"code"})

	// Releases

	NewReleases = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "releases_new_total",
		Help: "Releases seen for the first time, by nyaa category and kind (trusted, remake, batch or normal). The first page saved into an empty database isn't counted.",
	}, []string{"category", "kind"})
	DetectDelay = promauto.NewHistogram(prometheus.HistogramOpts{
		Namespace: ns, Name: "release_detect_delay_seconds",
		Help:    "Time from a release's publish time on nyaa to goneko first seeing it.",
		Buckets: []float64{5, 10, 20, 30, 45, 60, 90, 120, 300, 600, 1800, 3600},
	})
	PagesAllNew = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: ns, Name: "scrape_pages_all_new_total",
		Help: "Scrapes where every release on the page was new, so releases between this page and the last one were probably missed (not counted for an empty database).",
	})
	ReleasesStored = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: ns, Name: "releases_stored",
		Help: "Releases in MongoDB: the collection's size at startup, plus one for each new release since.",
	})

	// Announcing

	AnnounceRejected = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: ns, Name: "announcements_rejected_total",
		Help: "Releases not announced because the line wouldn't match autobrr's nyaa pattern.",
	})
	AnnounceMisparsed = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: ns, Name: "announcements_misparsed_total",
		Help: "Announcements sent that autobrr will split into the wrong fields.",
	})

	// IRC

	IRCConnects = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: ns, Name: "irc_connects_total",
		Help: "Successful IRC connections, including reconnects.",
	})
	IRCDisconnects = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: ns, Name: "irc_disconnects_total",
		Help: "IRC connections lost (or closed on shutdown).",
	})
	IRCSent = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "irc_messages_sent_total",
		Help: "Messages sent to IRC, by target.",
	}, []string{"target"})
	IRCDropped = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "irc_messages_dropped_total",
		Help: "Messages never sent, by reason: queue_full, send_error, or shutdown (still queued when the flush timed out).",
	}, []string{"reason"})
	IRCSendDelay = promauto.NewHistogram(prometheus.HistogramOpts{
		Namespace: ns, Name: "irc_send_delay_seconds",
		Help:    "Time a message waited between being queued and sent (rate limit plus any time disconnected).",
		Buckets: []float64{.01, .1, .5, 1, 2, 5, 10, 30, 60, 120, 300, 900},
	})
	IRCChannelJoined = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: ns, Name: "irc_channel_joined",
		Help: "1 while the bot is in the channel, 0 if not.",
	}, []string{"channel"})
	IRCChannelUsers = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: ns, Name: "irc_channel_users",
		Help: "Users in the channel (the bot included), from LIST: checked on join and every 5 minutes. Absent while the bot isn't in it.",
	}, []string{"channel"})
	IRCKicks = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "irc_kicks_total",
		Help: "Times the bot was kicked, by channel.",
	}, []string{"channel"})
	IRCRefused = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "irc_refused_total",
		Help: "Messages, joins or LISTs the server refused, by numeric (401, 403, 404, 471, 473, 474, 475, 477; 263 for a LIST refused while the server is busy).",
	}, []string{"code"})
	IRCNickRecoveries = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "irc_nick_recoveries_total",
		Help: "Attempts to win back the configured nick, by result: ok or failed.",
	}, []string{"result"})

	// MongoDB

	MongoDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: ns, Name: "mongo_operation_duration_seconds",
		Help:    "MongoDB operation latency, by operation.",
		Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 5},
	}, []string{"op"})
	MongoErrors = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "mongo_errors_total",
		Help: "Failed MongoDB operations, by operation.",
	}, []string{"op"})

	// Health

	Healthy = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: ns, Name: "healthy",
		Help: "1 if every health check passed in the latest round, 0 if not (what /api/health reports).",
	})
	HealthCheck = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: ns, Name: "health_check_ok",
		Help: "1 if the health check passed in the latest round, 0 if not.",
	}, []string{"check"})
)

func init() {
	// Create every series up front so they exist at 0 from the start:
	// rate() and increase() need a starting value to work from.
	for _, r := range []string{"ok", "error", "empty"} {
		Scrapes.WithLabelValues(r)
	}
	for _, r := range []string{"queue_full", "send_error", "shutdown"} {
		IRCDropped.WithLabelValues(r)
	}
	for _, r := range []string{"ok", "failed"} {
		IRCNickRecoveries.WithLabelValues(r)
	}
	for _, op := range []string{"upsert", "is_empty", "ping", "count"} {
		MongoErrors.WithLabelValues(op)
	}
}

// SetBuildInfo records the running version.
func SetBuildInfo(version string) {
	BuildInfo.WithLabelValues(version, runtime.Version()).Set(1)
}

// RegisterIRC exports the IRC client's live state, read at each scrape.
func RegisterIRC(connected func() bool, queued func() int) {
	promauto.NewGaugeFunc(prometheus.GaugeOpts{
		Namespace: ns, Name: "irc_connected",
		Help: "1 while connected to IRC, 0 if not.",
	}, func() float64 {
		if connected() {
			return 1
		}
		return 0
	})
	promauto.NewGaugeFunc(prometheus.GaugeOpts{
		Namespace: ns, Name: "irc_queue_length",
		Help: "Messages waiting in the IRC send queue.",
	}, func() float64 { return float64(queued()) })
}
