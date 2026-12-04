package announce

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ergochat/irc-go/ircmsg"

	"goneko/internal/metrics"
)

// channelKeeper keeps the bot in every channel in IRCConfig.Channels. It
// tracks which ones we're actually in (from the server's JOIN/PART/KICK
// lines, which ZNC also replays on connect) and joins any we're missing: on
// connect, shortly after a kick, and on a regular check for anything else
// (a ban that was lifted, a join that failed, ...).
type channelKeeper struct {
	irc  *IRC
	mu   sync.Mutex
	in   map[string]bool      // channel (lowercased) -> we're in it
	wait map[string]time.Time // channel -> don't rejoin before this (after a kick)
	kick map[string]kickState // channel -> recent kicks, for backoff
	size map[string]int       // channel -> users at the last LIST, for logging the change
	// LIST retries after the server refused it (263), this round of checks.
	listRetries  int
	retryPending bool          // a retry is already scheduled
	wake         chan struct{} // nudges the loop to check now
}

type kickState struct {
	last  time.Time
	delay time.Duration
}

func newChannelKeeper(i *IRC) *channelKeeper {
	for _, ch := range i.cfg.Channels {
		metrics.IRCChannelJoined.WithLabelValues(key(ch)).Set(0)
	}
	return &channelKeeper{
		irc:  i,
		in:   map[string]bool{},
		wait: map[string]time.Time{},
		kick: map[string]kickState{},
		size: map[string]int{},
		wake: make(chan struct{}, 1),
	}
}

func key(channel string) string { return strings.ToLower(channel) }

// register hooks the keeper into the connection's events.
func (k *channelKeeper) register() {
	conn, log := k.irc.conn, k.irc.log
	isMe := func(nick string) bool { return strings.EqualFold(nick, conn.CurrentNick()) }

	conn.AddCallback("JOIN", func(m ircmsg.Message) {
		if len(m.Params) > 0 && isMe(m.Nick()) {
			k.set(m.Params[0], true)
			log.Info().Str("channel", m.Params[0]).Msg("joined channel")
			k.listSize(m.Params[0])
		}
	})
	conn.AddCallback("PART", func(m ircmsg.Message) {
		if len(m.Params) > 0 && isMe(m.Nick()) {
			k.set(m.Params[0], false)
			log.Warn().Str("channel", m.Params[0]).Msg("left channel, will rejoin")
			k.nudge()
		}
	})
	// KICK <channel> <nick> [:reason]
	conn.AddCallback("KICK", func(m ircmsg.Message) {
		if len(m.Params) < 2 || !isMe(m.Params[1]) {
			return
		}
		channel, reason := m.Params[0], ""
		if len(m.Params) > 2 {
			reason = m.Params[2]
		}
		metrics.IRCKicks.WithLabelValues(key(channel)).Inc()
		delay := k.kicked(channel)
		log.Warn().Str("channel", channel).Str("by", m.Nick()).Str("reason", reason).
			Dur("rejoin_in", delay).Msg("kicked from channel")
		time.AfterFunc(delay, k.nudge)
	})
	// RPL_LIST (322): <me> <channel> <users> :<topic>, our LIST's answer.
	conn.AddCallback("322", func(m ircmsg.Message) {
		if len(m.Params) < 3 {
			return
		}
		users, err := strconv.Atoi(m.Params[2])
		if err != nil {
			return
		}
		k.sized(m.Params[1], users)
	})
	// RPL_TRYAGAIN (263): <me> <command> :<text>. plexus refuses every LIST,
	// even for one channel, for pace_wait after anyone's full LIST.
	conn.AddCallback("263", func(m ircmsg.Message) {
		if len(m.Params) > 1 && strings.EqualFold(m.Params[1], "LIST") {
			k.listRefused()
		}
	})
	// While disconnected we're in no channel, and their sizes are unknown.
	conn.AddDisconnectCallback(func(ircmsg.Message) {
		for _, ch := range k.irc.cfg.Channels {
			k.gauge(key(ch), false)
		}
	})
	conn.AddConnectCallback(func(ircmsg.Message) {
		// A new connection: we're in nothing until the server (or ZNC) says
		// otherwise.
		k.mu.Lock()
		clear(k.in)
		k.listRetries = 0
		k.mu.Unlock()
		for _, ch := range k.irc.cfg.Channels {
			k.gauge(key(ch), false)
		}
		// ircevent doesn't count the connection as Connected() until after
		// its connect callbacks have run, so don't let joinMissing check.
		k.join(k.missing(), false)
	})
}

func (k *channelKeeper) set(channel string, in bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.in[key(channel)] = in
	k.gauge(key(channel), in)
}

// gauge updates goneko_irc_channel_joined, for our own channels only (a
// JOIN for anything else, e.g. forced by the server, isn't worth a series).
func (k *channelKeeper) gauge(c string, in bool) {
	for _, ch := range k.irc.cfg.Channels {
		if key(ch) == c {
			v := 0.0
			if in {
				v = 1
			}
			metrics.IRCChannelJoined.WithLabelValues(c).Set(v)
			if !in {
				// Stale once we're out: absent until we're back and LIST again.
				metrics.IRCChannelUsers.DeleteLabelValues(c)
			}
			return
		}
	}
}

// kicked records a kick and returns how long to wait before rejoining:
// kickRejoinDelay, doubling for each further kick within kickMemory, up to
// kickMaxDelay, so we don't get into a kick/rejoin war.
func (k *channelKeeper) kicked(channel string) time.Duration {
	k.mu.Lock()
	defer k.mu.Unlock()
	c := key(channel)
	k.in[c] = false
	k.gauge(c, false)
	s := k.kick[c]
	now := time.Now()
	if s.delay == 0 || now.Sub(s.last) > k.irc.kickMemory {
		s.delay = k.irc.kickRejoinDelay
	} else {
		s.delay = min(s.delay*2, k.irc.kickMaxDelay)
	}
	s.last = now
	k.kick[c] = s
	k.wait[c] = now.Add(s.delay)
	return s.delay
}

func (k *channelKeeper) nudge() {
	select {
	case k.wake <- struct{}{}:
	default:
	}
}

// missing returns the configured channels we're not in and may join now.
func (k *channelKeeper) missing() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := time.Now()
	var out []string
	for _, ch := range k.irc.cfg.Channels {
		c := key(ch)
		if !k.in[c] && !now.Before(k.wait[c]) {
			out = append(out, ch)
		}
	}
	return out
}

// joinMissing sends JOIN for every channel we should be in but aren't, as a
// warning: by now we expected to be there.
func (k *channelKeeper) joinMissing() {
	if !k.irc.conn.Connected() {
		return
	}
	k.join(k.missing(), true)
}

func (k *channelKeeper) join(channels []string, warn bool) {
	for _, ch := range channels {
		if warn {
			k.irc.log.Warn().Str("channel", ch).Msg("not in channel, joining")
		} else {
			k.irc.log.Info().Str("channel", ch).Msg("joining channel")
		}
		if err := k.irc.conn.Join(ch); err != nil {
			k.irc.log.Error().Err(err).Str("channel", ch).Msg("join channel")
		}
	}
}

// loop re-checks every channelCheckInterval, or straight away when nudged
// (after a kick's delay, or a part), and asks for each channel's size every
// channelSizeInterval.
func (k *channelKeeper) loop(ctx context.Context) {
	t := time.NewTicker(k.irc.channelCheckInterval)
	defer t.Stop()
	sizes := time.NewTicker(k.irc.channelSizeInterval)
	defer sizes.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sizes.C:
			k.mu.Lock()
			k.listRetries = 0 // a new round
			k.mu.Unlock()
			k.listSizes()
			continue
		case <-t.C:
		case <-k.wake:
		}
		k.joinMissing()
	}
}

// listSizes asks the server for the size of every channel we're in.
func (k *channelKeeper) listSizes() {
	if !k.irc.conn.Connected() {
		return
	}
	k.mu.Lock()
	var in []string
	for _, ch := range k.irc.cfg.Channels {
		if k.in[key(ch)] {
			in = append(in, ch)
		}
	}
	k.mu.Unlock()
	for _, ch := range in {
		k.listSize(ch)
	}
}

// listSize sends LIST for one channel; the 322 reply lands in sized. LIST
// with a channel is a single line back, unlike NAMES, which lists every
// nick (thousands, in a big channel).
func (k *channelKeeper) listSize(channel string) {
	if err := k.irc.conn.Send("LIST", channel); err != nil {
		k.irc.log.Debug().Err(err).Str("channel", channel).Msg("list channel")
	}
}

// maxListRetries is how many times a refused LIST is retried (every
// listRetryDelay) before waiting for the next round of checks.
const maxListRetries = 3

// listRefused retries the size checks shortly after the server refuses a
// LIST. Without this, a refusal would leave the channel's size stale until
// the next round.
func (k *channelKeeper) listRefused() {
	metrics.IRCRefused.WithLabelValues("263").Inc()
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.retryPending {
		return // one retry covers every channel
	}
	if k.listRetries >= maxListRetries {
		if k.listRetries == maxListRetries {
			k.listRetries++ // say so once per round
			k.irc.log.Warn().Int("retries", maxListRetries).Dur("next_check", k.irc.channelSizeInterval).
				Msg("server keeps refusing LIST, channel sizes are stale until the next check")
		}
		return
	}
	k.listRetries++
	k.retryPending = true
	k.irc.log.Debug().Dur("retry_in", k.irc.listRetryDelay).Msg("server refused LIST (busy), retrying")
	time.AfterFunc(k.irc.listRetryDelay, func() {
		k.mu.Lock()
		k.retryPending = false
		k.mu.Unlock()
		k.listSizes()
	})
}

// sized records a channel's user count from a LIST reply, for our own
// channels only.
func (k *channelKeeper) sized(channel string, users int) {
	c := key(channel)
	if !slices.ContainsFunc(k.irc.cfg.Channels, func(ch string) bool { return key(ch) == c }) {
		return
	}
	k.mu.Lock()
	prev, seen := k.size[c]
	k.size[c] = users
	k.mu.Unlock()

	metrics.IRCChannelUsers.WithLabelValues(c).Set(float64(users))
	ev := k.irc.log.Info().Str("channel", channel).Int("users", users)
	if seen {
		ev = ev.Int("change", users-prev)
	}
	ev.Msg("channel size")
}
