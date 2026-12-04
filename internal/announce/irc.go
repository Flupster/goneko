package announce

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/dcarbone/zadapters/zstdlog"
	"github.com/ergochat/irc-go/ircevent"
	"github.com/ergochat/irc-go/ircfmt"
	"github.com/ergochat/irc-go/ircmsg"
	"github.com/rs/zerolog"
	"golang.org/x/time/rate"

	"goneko/internal/metrics"
)

const (
	// One message per second, like the old floodProtectionDelay: 1000.
	// ircevent has no flood protection of its own, so this is what keeps the
	// network from kicking us when a scrape finds lots of new releases.
	sendInterval = time.Second
	// Outgoing messages waiting to be sent. A busy scrape is ~75 releases plus
	// a few #subsplease lines, so this has plenty of headroom, and it holds
	// the announcements from a long time disconnected.
	sendQueueSize = 512
)

type IRCConfig struct {
	Host             string
	Port             string
	Nick             string
	Password         string // server password (PASS)
	NickServPassword string
	// Channels the bot stays in: joined on connect, and rejoined if it's
	// kicked or otherwise ends up outside one.
	Channels []string
	// TLS, if set, encrypts the connection (see TLSConfig). nil is plain TCP.
	TLS *tls.Config
}

type outgoing struct {
	target, message string
	queued          time.Time // for the send-delay metric
}

// IRC is a Sender backed by a live IRC connection.
type IRC struct {
	cfg      IRCConfig
	conn     *ircevent.Connection
	log      zerolog.Logger
	queue    chan outgoing
	quitting atomic.Bool // set once we've sent QUIT, so the server's ERROR reply isn't logged as a failure
	// When we last lost (or hadn't yet made) the connection, as UnixNano; 0
	// while connected. For the health check, see DisconnectedFor.
	downSince atomic.Int64

	// Nick recovery timing; shortened in tests.
	nickCheckInterval time.Duration // how often to check we still have our nick
	nickMaxBackoff    time.Duration // longest wait between failed recovery attempts
	nickStepDelay     time.Duration // pause between NickServ commands

	// Channel keeping (see channels.go); shortened in tests.
	channels             *channelKeeper
	channelCheckInterval time.Duration // how often to rejoin any missing channel
	kickRejoinDelay      time.Duration // wait after a kick before rejoining
	kickMaxDelay         time.Duration // longest wait, after repeated kicks
	kickMemory           time.Duration // kicks further apart than this start over
	channelSizeInterval  time.Duration // how often to check (and log) each channel's user count
	listRetryDelay       time.Duration // wait before retrying a LIST the server refused

	// Sending; shortened in tests.
	reconnectPoll time.Duration // how often a held message checks whether we're back
	flushTimeout  time.Duration // how long shutdown spends sending what's still queued
}

func NewIRC(cfg IRCConfig, log zerolog.Logger) *IRC {
	conn := &ircevent.Connection{
		Server:        net.JoinHostPort(cfg.Host, cfg.Port),
		Nick:          cfg.Nick,
		User:          cfg.Nick,
		RealName:      cfg.Nick,
		Password:      cfg.Password,
		KeepAlive:     4 * time.Minute,
		Timeout:       2 * time.Minute,
		ReconnectFreq: 15 * time.Second,
		Log:           zstdlog.NewStdLoggerWithLevel(log, zerolog.TraceLevel),
		// Does the TLS handshake (if cfg.TLS) itself rather than through
		// ircevent's UseTLS, so that with --debug it can still log every line
		// in and out (minus NICK/JOIN/PART), with the server and NickServ
		// passwords blanked.
		DialContext: dialer(log, cfg.TLS, cfg.Password, cfg.NickServPassword),
	}
	i := &IRC{cfg: cfg, conn: conn, log: log, queue: make(chan outgoing, sendQueueSize),
		nickCheckInterval: 10 * time.Second,
		nickMaxBackoff:    5 * time.Minute,
		nickStepDelay:     time.Second,

		channelCheckInterval: 30 * time.Second,
		kickRejoinDelay:      5 * time.Second,
		kickMaxDelay:         5 * time.Minute,
		kickMemory:           10 * time.Minute,
		channelSizeInterval:  5 * time.Minute,
		listRetryDelay:       15 * time.Second, // Rizon's pace_wait is about 10s

		reconnectPoll: time.Second,
		// main waits FlushTimeout+3s for Run to return; together they stay
		// under Docker's default 10s stop grace period.
		flushTimeout: FlushTimeout,
	}
	i.channels = newChannelKeeper(i)
	i.downSince.Store(time.Now().UnixNano())

	// ircevent updates CurrentNick before our callbacks run, so a NICK whose
	// new value matches it is our own nick changing.
	conn.AddCallback("NICK", func(m ircmsg.Message) {
		if len(m.Params) > 0 && m.Params[0] == conn.CurrentNick() {
			log.Info().Str("from", m.Nick()).Str("to", m.Params[0]).Msg("nick changed")
		}
	})
	conn.AddConnectCallback(func(ircmsg.Message) {
		metrics.IRCConnects.Inc()
		i.downSince.Store(0)
		log.Info().Str("nick", conn.CurrentNick()).Strs("channels", cfg.Channels).Msg("irc connected")
		// Identify straight away when we got our nick, before NickServ's
		// protection renames us to a Guest nick. (If we didn't get it, nick
		// recovery identifies once it has it back.) Behind ZNC this is
		// usually already done and NickServ just says so.
		if cfg.NickServPassword != "" && conn.CurrentNick() == cfg.Nick {
			_ = conn.Privmsg("NickServ", "IDENTIFY "+cfg.NickServPassword)
		}
	})
	// Joining happens in the channel keeper's connect callback, registered
	// after the one above so we IDENTIFY first and get auto-voice on join.
	i.channels.register()
	conn.AddDisconnectCallback(func(ircmsg.Message) {
		metrics.IRCDisconnects.Inc()
		i.downSince.CompareAndSwap(0, time.Now().UnixNano())
		log.Warn().Msg("irc disconnected")
	})
	// Surface NickServ and ChanServ replies so nick recovery and our
	// ChanServ UP are visible in the logs.
	conn.AddCallback("NOTICE", func(m ircmsg.Message) {
		from := strings.ToLower(m.Nick())
		if (from == "nickserv" || from == "chanserv") && len(m.Params) > 1 {
			log.Info().Str("notice", ircfmt.Strip(m.Params[1])).Msg(from)
		}
	})

	// The server answers a message it won't deliver (or a join it refuses)
	// with an error numeric; without these, such failures would be silent.
	// Params are: our nick, the target, the reason.
	refused := func(msg string) func(ircmsg.Message) {
		return func(m ircmsg.Message) {
			var target, reason string
			if len(m.Params) > 1 {
				target = m.Params[1]
			}
			if len(m.Params) > 2 {
				reason = m.Params[len(m.Params)-1]
			}
			metrics.IRCRefused.WithLabelValues(m.Command).Inc()
			log.Warn().Str("code", m.Command).Str("target", target).Str("reason", reason).Msg(msg)
		}
	}
	for _, code := range []string{
		"401", // ERR_NOSUCHNICK: no such nick/channel
		"403", // ERR_NOSUCHCHANNEL
		"404", // ERR_CANNOTSENDTOCHAN: e.g. +n and we're not in it, or +m
		"477", // ERR_NEEDREGGEDNICK: channel needs an identified nick
	} {
		conn.AddCallback(code, refused("irc refused message"))
	}
	for _, code := range []string{
		"471", // ERR_CHANNELISFULL
		"473", // ERR_INVITEONLYCHAN
		"474", // ERR_BANNEDFROMCHAN
		"475", // ERR_BADCHANNELKEY
	} {
		conn.AddCallback(code, refused("irc refused join"))
	}
	conn.AddCallback("ERROR", func(m ircmsg.Message) {
		if i.quitting.Load() {
			log.Debug().Strs("params", m.Params).Msg("irc closed after quit")
			return
		}
		log.Error().Strs("params", m.Params).Msg("irc error")
	})
	return i
}

// FlushTimeout is how long shutdown keeps sending queued messages before it
// quits IRC and drops the rest.
const FlushTimeout = 5 * time.Second

// DisconnectedFor is how long the bot has been without an IRC connection
// (counting from startup before the first one), or 0 while connected.
func (i *IRC) DisconnectedFor() time.Duration {
	since := i.downSince.Load()
	if since == 0 {
		return 0
	}
	return time.Since(time.Unix(0, since))
}

// Connected reports whether the IRC connection is up.
func (i *IRC) Connected() bool { return i.conn.Connected() }

// QueueLen is how many messages are waiting to be sent.
func (i *IRC) QueueLen() int { return len(i.queue) }

// Say queues a message; it's sent by the rate-limited send loop.
func (i *IRC) Say(target, message string) {
	select {
	case i.queue <- outgoing{target, message, time.Now()}:
	default:
		metrics.IRCDropped.WithLabelValues("queue_full").Inc()
		i.log.Warn().Str("target", target).Msg("irc send queue full, dropping message")
	}
}

// Run connects and keeps the connection alive until ctx is cancelled.
// ircevent reconnects on its own once the first connection succeeds.
func (i *IRC) Run(ctx context.Context) {
	for {
		i.log.Info().Str("server", i.conn.Server).Bool("tls", i.cfg.TLS != nil).Msg("connecting to irc")
		err := i.conn.Connect()
		if err == nil {
			break
		}
		i.log.Error().Err(err).Msg("irc connect failed, retrying")
		select {
		case <-ctx.Done():
			return
		case <-time.After(i.conn.ReconnectFreq):
		}
	}

	sendDone := make(chan struct{})
	go func() {
		i.sendLoop(ctx)
		close(sendDone)
	}()
	go func() {
		<-ctx.Done()
		// sendLoop sends what's still queued first (up to flushTimeout).
		<-sendDone
		i.quitting.Store(true)
		i.conn.Quit()
	}()
	go i.recoverNickLoop(ctx)
	go i.channels.loop(ctx)

	i.conn.Loop()
}

// sendLoop sends queued messages, at most one per sendInterval. By the time a
// message is queued its release is already saved as seen, so an unsent
// message is an announcement lost for good: while we're disconnected, the
// message waits for the reconnect instead of being dropped. On shutdown, it
// sends what's left in the queue before returning.
func (i *IRC) sendLoop(ctx context.Context) {
	limiter := rate.NewLimiter(rate.Every(sendInterval), 1)
	for {
		var msg outgoing
		select {
		case <-ctx.Done():
			i.flush(limiter, nil)
			return
		case msg = <-i.queue:
		}
		if !i.deliver(ctx, limiter, msg) {
			i.flush(limiter, &msg)
			return
		}
	}
}

// deliver sends msg, waiting for a reconnect if we're disconnected, and
// retrying if the connection drops as we send it. It returns false, with
// msg unsent, if ctx is cancelled first.
func (i *IRC) deliver(ctx context.Context, limiter *rate.Limiter, msg outgoing) bool {
	held := false
	for {
		if !i.conn.Connected() {
			if !held {
				held = true
				i.log.Warn().Str("target", msg.target).Int("queued", len(i.queue)+1).
					Msg("irc not connected, holding messages until it reconnects")
			}
			if !i.sleep(ctx, i.reconnectPoll) {
				return false
			}
			continue
		}
		if err := limiter.Wait(ctx); err != nil {
			return false
		}
		err := i.conn.Privmsg(msg.target, msg.message)
		if errors.Is(err, ircevent.ClientDisconnected) {
			continue
		}
		if err != nil {
			// Not something a retry fixes (e.g. a line too long to send).
			metrics.IRCDropped.WithLabelValues("send_error").Inc()
			i.log.Error().Err(err).Str("target", msg.target).Msg("send message")
			return true
		}
		metrics.IRCSent.WithLabelValues(msg.target).Inc()
		metrics.IRCSendDelay.Observe(time.Since(msg.queued).Seconds())
		if held {
			i.log.Info().Str("target", msg.target).Msg("irc reconnected, sending held messages")
		}
		return true
	}
}

// flush sends pending (if not nil) and then everything still queued, giving
// up after flushTimeout or if we're disconnected.
func (i *IRC) flush(limiter *rate.Limiter, pending *outgoing) {
	var msgs []outgoing
	if pending != nil {
		msgs = append(msgs, *pending)
	}
	for len(i.queue) > 0 {
		msgs = append(msgs, <-i.queue)
	}
	if len(msgs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), i.flushTimeout)
	defer cancel()
	i.log.Info().Int("queued", len(msgs)).Msg("sending queued messages before quitting")
	for n, msg := range msgs {
		if !i.conn.Connected() || !i.deliver(ctx, limiter, msg) {
			metrics.IRCDropped.WithLabelValues("shutdown").Add(float64(len(msgs) - n))
			i.log.Warn().Int("dropped", len(msgs)-n).Msg("couldn't send every queued message before quitting")
			return
		}
	}
}

// recoverNickLoop checks every nickCheckInterval that we still have our nick
// and runs recoverNick when we don't. Failed attempts back off (doubling up to
// nickMaxBackoff) so a wrong password doesn't spam NickServ forever.
func (i *IRC) recoverNickLoop(ctx context.Context) {
	wait := i.nickCheckInterval
	for {
		if !i.sleep(ctx, wait) {
			return
		}
		current := i.conn.CurrentNick()
		if !i.conn.Connected() || current == "" || current == i.cfg.Nick {
			wait = i.nickCheckInterval
			continue
		}
		i.log.Warn().Str("current", current).Str("expected", i.cfg.Nick).Msg("nick mismatch, recovering")

		if !i.recoverNick(ctx) {
			return
		}
		if i.conn.CurrentNick() == i.cfg.Nick {
			metrics.IRCNickRecoveries.WithLabelValues("ok").Inc()
			i.log.Info().Str("nick", i.cfg.Nick).Msg("nick recovered")
			// We joined our channels before we were identified, so ChanServ
			// never gave us our access modes (e.g. auto-voice). Anope only
			// re-checks them on IDENTIFY, and RECOVER logs us in without
			// that, so ask ChanServ to apply them now.
			for _, ch := range i.cfg.Channels {
				_ = i.conn.Privmsg("ChanServ", "UP "+ch)
			}
			wait = i.nickCheckInterval
			continue
		}
		metrics.IRCNickRecoveries.WithLabelValues("failed").Inc()
		wait = min(wait*2, i.nickMaxBackoff)
		i.log.Warn().Dur("retry_in", wait).Msg("nick recovery failed")
	}
}

// recoverNick runs Rizon's (Anope-style) NickServ recovery, see
// https://wiki.rizon.net/index.php?title=Services_Commands:
//
//	RECOVER <nick> <pw>  remove whoever is using the nick (a ghost or another
//	                     user). Anope 2.x also logs us in and moves us onto
//	                     the nick, which ends recovery right there.
//	RELEASE <nick> <pw>  older services instead hold the nick after RECOVER;
//	                     this ends the hold so we can take it
//	NICK <nick>          take it back
//	IDENTIFY <pw>        log in, so nick protection doesn't rename us again
//
// NICK must come after RELEASE, or it fails while services still hold the
// nick. Returns false if ctx was cancelled.
func (i *IRC) recoverNick(ctx context.Context) bool {
	// Without a password these only work if we're already identified (e.g.
	// ZNC's nickserv module logged us in), which is still worth a try.
	withPw := func(cmd string) string {
		if i.cfg.NickServPassword == "" {
			return cmd
		}
		return cmd + " " + i.cfg.NickServPassword
	}

	_ = i.conn.Privmsg("NickServ", withPw("RECOVER "+i.cfg.Nick))
	if !i.sleep(ctx, i.nickStepDelay) {
		return false
	}
	if i.conn.CurrentNick() == i.cfg.Nick {
		return true
	}

	_ = i.conn.Privmsg("NickServ", withPw("RELEASE "+i.cfg.Nick))
	if !i.sleep(ctx, i.nickStepDelay) {
		return false
	}
	i.conn.SetNick(i.cfg.Nick)
	if i.cfg.NickServPassword != "" {
		_ = i.conn.Privmsg("NickServ", "IDENTIFY "+i.cfg.NickServPassword)
	}
	// Let the server answer the NICK before the caller checks the result.
	return i.sleep(ctx, i.nickStepDelay)
}

// sleep waits d, returning false if ctx was cancelled first.
func (i *IRC) sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
