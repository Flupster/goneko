package announce

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goneko/internal/metrics"
)

type line struct {
	text string
	at   time.Time
	err  error // set (with no text) if reading from the client failed
}

type fakeServerOpts struct {
	// reserveNick makes the server refuse this nick at registration (like
	// services refusing a registered nick to a client that isn't identified). Later
	// NICK changes to it are accepted.
	reserveNick string
	// refuseNickAlways also refuses later NICK changes to reserveNick, so
	// recovery can never succeed.
	refuseNickAlways bool
	// recoverRestores makes NickServ RECOVER move the client straight onto
	// reserveNick, like Anope 2.x does.
	recoverRestores bool
	// nickServNotice / chanServNotice, if set, are sent right after the welcome.
	nickServNotice string
	chanServNotice string
	// refuseTarget makes the server answer PRIVMSGs to it with
	// 404 ERR_CANNOTSENDTOCHAN instead of delivering them.
	refuseTarget string
	// refuseJoins makes the server refuse this many JOINs (474, banned)
	// before accepting them.
	refuseJoins int
	// kickOnFirstJoin makes the server kick the client right after its
	// first successful JOIN.
	kickOnFirstJoin bool
	// dropAfterJoin makes the server close the first connection right after
	// confirming its first JOIN, so the client has to reconnect.
	dropAfterJoin bool
	// channelUsers is the user count the server reports to LIST; it grows by
	// one on every LIST.
	channelUsers int
	// refuseLists makes the server answer this many LISTs with 263 (busy),
	// like plexus within pace_wait of someone's full LIST.
	refuseLists int
	// dropOnList makes the server close the first connection when it gets a
	// LIST, which the client sends once it has handled its JOIN.
	dropOnList bool
	// tlsCert makes the server speak TLS with this certificate.
	tlsCert *tls.Certificate
}

// fakeIRCServer accepts clients one at a time (a reconnect is the next
// connection), completes registration, and reports every line they send.
func fakeIRCServer(t *testing.T, opts fakeServerOpts) (host, port string, lines <-chan line) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	addr := ln.Addr().String()
	if opts.tlsCert != nil {
		ln = tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{*opts.tlsCert}})
	}

	out := make(chan line, 100)
	handle := func(conn net.Conn, first bool) {
		defer conn.Close()
		send := func(s string) { _, _ = conn.Write([]byte(s + "\r\n")) }

		var nick string
		gotUser, registered := false, false
		joinsRefused, kicked, users, listsRefused := 0, false, opts.channelUsers, 0
		// Like a real server, only welcome the client once it has both sent
		// USER and been given a nick it's allowed to use.
		maybeWelcome := func() {
			if gotUser && nick != "" && !registered {
				registered = true
				send(":fake 001 " + nick + " :welcome")
				send(":fake 422 " + nick + " :no motd")
				if opts.nickServNotice != "" {
					send(":NickServ!services@services NOTICE " + nick + " :" + opts.nickServNotice)
				}
				if opts.chanServNotice != "" {
					send(":ChanServ!services@services NOTICE " + nick + " :" + opts.chanServNotice)
				}
			}
		}
		sc := bufio.NewScanner(conn)
		for sc.Scan() {
			text := sc.Text()
			out <- line{text: text, at: time.Now()}
			fields := strings.Fields(text)
			if len(fields) == 0 {
				continue
			}
			switch fields[0] {
			case "CAP":
				if len(fields) > 1 && fields[1] == "LS" {
					send(":fake CAP * LS :")
				}
			case "PRIVMSG":
				if opts.refuseTarget != "" && len(fields) > 1 && fields[1] == opts.refuseTarget {
					send(":fake 404 " + nick + " " + opts.refuseTarget + " :Cannot send to channel")
				}
				if opts.recoverRestores && len(fields) > 2 && fields[1] == "NickServ" && fields[2] == ":RECOVER" {
					send(":" + nick + "!u@h NICK " + opts.reserveNick)
					nick = opts.reserveNick
				}
			case "NICK":
				switch {
				case fields[1] == opts.reserveNick && (!registered || opts.refuseNickAlways):
					send(":fake 433 * " + fields[1] + " :Nickname is reserved by a different account")
				case registered:
					send(":" + nick + "!u@h NICK " + fields[1])
					nick = fields[1]
				default:
					nick = fields[1]
					maybeWelcome()
				}
			case "USER":
				gotUser = true
				maybeWelcome()
			case "JOIN":
				if len(fields) < 2 {
					break
				}
				channel := fields[1]
				if joinsRefused < opts.refuseJoins {
					joinsRefused++
					send(":fake 474 " + nick + " " + channel + " :Cannot join channel (+b)")
					break
				}
				// Like a real server, confirm the join back to the client.
				send(":" + nick + "!u@h JOIN " + channel)
				if opts.kickOnFirstJoin && !kicked {
					kicked = true
					send(":ChanOp!u@h KICK " + channel + " " + nick + " :testing kicks")
				}
				if opts.dropAfterJoin && first {
					return
				}
			case "LIST":
				if opts.dropOnList && first {
					return
				}
				if listsRefused < opts.refuseLists {
					listsRefused++
					send(":fake 263 " + nick + " LIST :Server load is temporarily too heavy. Please wait a while and try again.")
					break
				}
				if len(fields) > 1 {
					send(":fake 321 " + nick + " Channel :Users  Name")
					send(":fake 322 " + nick + " " + fields[1] + " " + strconv.Itoa(users) + " :[+nt] some topic")
					send(":fake 323 " + nick + " :End of /LIST")
					users++
				}
			case "PING":
				send(":fake PONG fake " + fields[1])
			case "QUIT":
				// Like a real server: confirm and hang up.
				send("ERROR :Closing link (quit)")
				return
			}
		}
		// Report read errors to the test instead of looking like the client
		// went quiet. Non-blocking so we never hang after the test finishes.
		if err := sc.Err(); err != nil {
			select {
			case out <- line{err: err, at: time.Now()}:
			default:
			}
		}
	}
	go func() {
		for first := true; ; first = false {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			handle(conn, first)
		}
	}()

	host, port, err = net.SplitHostPort(addr)
	require.NoError(t, err)
	return host, port, out
}

// collect reads lines until done returns true or the context expires.
func collect(t *testing.T, ctx context.Context, lines <-chan line, done func([]line) bool) []line {
	t.Helper()
	var got []line
	for !done(got) {
		select {
		case l := <-lines:
			require.NoError(t, l.err, "fake server failed reading from client")
			got = append(got, l)
		case <-ctx.Done():
			var texts []string
			for _, l := range got {
				texts = append(texts, l.text)
			}
			t.Fatalf("timed out; client sent:\n%s", strings.Join(texts, "\n"))
		}
	}
	return got
}

func TestIRC_JoinsAndRateLimitsMessages(t *testing.T) {
	host, port, lines := fakeIRCServer(t, fakeServerOpts{})
	irc := NewIRC(IRCConfig{Host: host, Port: port, Nick: "neko", Password: "pass", Channels: []string{"#nyaannounce"}}, zerolog.Nop())
	sent := testutil.ToFloat64(metrics.IRCSent.WithLabelValues("#nyaannounce"))
	connects := testutil.ToFloat64(metrics.IRCConnects)
	delays := histogramCount(t, metrics.IRCSendDelay)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	// Queue a burst before we're even connected, like a big scrape would.
	for _, m := range []string{"one", "two", "three"} {
		irc.Say("#nyaannounce", m)
	}

	var (
		msgs             []line
		sawPass, sawJoin bool
	)
	collect(t, ctx, lines, func(ls []line) bool {
		if len(ls) == 0 {
			return false
		}
		switch l := ls[len(ls)-1]; {
		case l.text == "PASS pass":
			sawPass = true
		case l.text == "JOIN #nyaannounce":
			sawJoin = true
		case strings.HasPrefix(l.text, "PRIVMSG "):
			msgs = append(msgs, l)
		}
		return len(msgs) == 3
	})

	assert.True(t, sawPass, "server password should be sent")
	assert.True(t, sawJoin, "should join the channel on connect")
	assert.Equal(t, "PRIVMSG #nyaannounce one", msgs[0].text)
	assert.Equal(t, "PRIVMSG #nyaannounce two", msgs[1].text)
	assert.Equal(t, "PRIVMSG #nyaannounce three", msgs[2].text)

	// Allow a little scheduler slack below the 1s interval.
	const minGap = sendInterval - 50*time.Millisecond
	assert.GreaterOrEqual(t, msgs[1].at.Sub(msgs[0].at), minGap)
	assert.GreaterOrEqual(t, msgs[2].at.Sub(msgs[1].at), minGap)

	require.Eventually(t, func() bool {
		return testutil.ToFloat64(metrics.IRCSent.WithLabelValues("#nyaannounce"))-sent == 3
	}, time.Second, 5*time.Millisecond)
	assert.Equal(t, 1.0, testutil.ToFloat64(metrics.IRCConnects)-connects)
	assert.Equal(t, uint64(3), histogramCount(t, metrics.IRCSendDelay)-delays)
	assert.Equal(t, 1.0, testutil.ToFloat64(metrics.IRCChannelJoined.WithLabelValues("#nyaannounce")))
}

// histogramCount is how many observations h has had.
func histogramCount(t *testing.T, h prometheus.Histogram) uint64 {
	t.Helper()
	var m dto.Metric
	require.NoError(t, h.Write(&m))
	return m.GetHistogram().GetSampleCount()
}

// recoverySteps collects the NickServ commands and the NICK change the bot
// sends while recovering (registration-time NICKs are ignored), until n.
func recoverySteps(t *testing.T, ctx context.Context, lines <-chan line, n int) []string {
	t.Helper()
	var steps []string
	collect(t, ctx, lines, func(ls []line) bool {
		if len(ls) == 0 {
			return false
		}
		l := ls[len(ls)-1].text
		if strings.HasPrefix(l, "PRIVMSG NickServ ") || (strings.HasPrefix(l, "NICK ") && len(steps) > 0) {
			steps = append(steps, l)
		}
		return len(steps) == n
	})
	return steps
}

// newRecoveryIRC returns a client with recovery timings shrunk for tests.
func newRecoveryIRC(host, port, password string) *IRC {
	irc := NewIRC(IRCConfig{
		Host: host, Port: port, Nick: "NekoNeko", Channels: []string{"#nyaannounce"},
		NickServPassword: password,
	}, zerolog.Nop())
	irc.nickCheckInterval = 100 * time.Millisecond
	irc.nickStepDelay = 20 * time.Millisecond
	irc.nickMaxBackoff = 400 * time.Millisecond
	return irc
}

func TestIRC_RecoversNick(t *testing.T) {
	host, port, lines := fakeIRCServer(t, fakeServerOpts{reserveNick: "NekoNeko"})
	irc := newRecoveryIRC(host, port, "hunter2")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	// Registration is refused for NekoNeko, so the client falls back to another
	// nick. RECOVER doesn't hand it back here (older services hold the nick
	// instead), so recovery should continue with the full sequence, in order.
	assert.Equal(t, []string{
		"PRIVMSG NickServ :RECOVER NekoNeko hunter2",
		"PRIVMSG NickServ :RELEASE NekoNeko hunter2",
		"NICK NekoNeko",
		"PRIVMSG NickServ :IDENTIFY hunter2",
	}, recoverySteps(t, ctx, lines, 4))

	// Once the server confirms the NICK, the bot is back on its nick and
	// recovery stops.
	assert.Eventually(t, func() bool { return irc.conn.CurrentNick() == "NekoNeko" }, 2*time.Second, 20*time.Millisecond)
}

func TestIRC_RecoversNick_NoPassword(t *testing.T) {
	host, port, lines := fakeIRCServer(t, fakeServerOpts{reserveNick: "NekoNeko"})
	irc := newRecoveryIRC(host, port, "")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	// Without a password the commands are sent bare (they work if ZNC already
	// identified us), and there's nothing to IDENTIFY with.
	assert.Equal(t, []string{
		"PRIVMSG NickServ :RECOVER NekoNeko",
		"PRIVMSG NickServ :RELEASE NekoNeko",
		"NICK NekoNeko",
	}, recoverySteps(t, ctx, lines, 3))

	assert.Never(t, func() bool {
		select {
		case l := <-lines:
			return strings.Contains(l.text, "IDENTIFY")
		default:
			return false
		}
	}, 300*time.Millisecond, 10*time.Millisecond, "no password means no IDENTIFY")
}

func TestIRC_RecoverStopsWhenServicesRestoreNick(t *testing.T) {
	host, port, lines := fakeIRCServer(t, fakeServerOpts{reserveNick: "NekoNeko", recoverRestores: true})
	irc := newRecoveryIRC(host, port, "hunter2")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	// Anope 2.x: RECOVER alone logs us in and moves us onto the nick.
	assert.Equal(t, []string{"PRIVMSG NickServ :RECOVER NekoNeko hunter2"}, recoverySteps(t, ctx, lines, 1))
	assert.Eventually(t, func() bool { return irc.conn.CurrentNick() == "NekoNeko" }, 2*time.Second, 10*time.Millisecond)

	// ...so the only follow-up is asking ChanServ for our channel modes
	// (RECOVER's login doesn't trigger auto-voice): no RELEASE / NICK /
	// IDENTIFY noise.
	var after []string
	deadline := time.After(500 * time.Millisecond)
collect:
	for {
		select {
		case l := <-lines:
			after = append(after, l.text)
		case <-deadline:
			break collect
		}
	}
	assert.Contains(t, after, "PRIVMSG ChanServ :UP #nyaannounce")
	for _, l := range after {
		assert.False(t, strings.HasPrefix(l, "PRIVMSG NickServ ") || strings.HasPrefix(l, "NICK "),
			"recovery should stop once the nick is back, but sent %q", l)
	}
}

func TestIRC_RecoverBacksOff(t *testing.T) {
	host, port, lines := fakeIRCServer(t, fakeServerOpts{reserveNick: "NekoNeko", refuseNickAlways: true})
	irc := newRecoveryIRC(host, port, "hunter2")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	// Recovery never succeeds, so the waits between attempts should be
	// 100ms (check interval) -> 200ms -> 400ms -> 400ms (capped).
	var recovers []time.Time
	collect(t, ctx, lines, func(ls []line) bool {
		if len(ls) > 0 && strings.HasPrefix(ls[len(ls)-1].text, "PRIVMSG NickServ :RECOVER ") {
			recovers = append(recovers, ls[len(ls)-1].at)
		}
		return len(recovers) == 4
	})
	gap1 := recovers[1].Sub(recovers[0])
	gap2 := recovers[2].Sub(recovers[1])
	gap3 := recovers[3].Sub(recovers[2])
	t.Logf("gaps between attempts: %v %v %v", gap1, gap2, gap3)

	assert.Greater(t, gap2, gap1+100*time.Millisecond, "wait should double after a failure")
	assert.InDelta(t, gap2, gap3, float64(100*time.Millisecond), "wait should be capped at nickMaxBackoff")
}

func TestIRC_IdentifiesOnConnect(t *testing.T) {
	host, port, lines := fakeIRCServer(t, fakeServerOpts{})
	irc := newRecoveryIRC(host, port, "hunter2")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	// We got our nick, so identify right away, before NickServ's protection
	// timer renames us.
	assert.Equal(t, []string{"PRIVMSG NickServ :IDENTIFY hunter2"}, recoverySteps(t, ctx, lines, 1))
}

// syncBuffer is a goroutine-safe log sink for tests.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestIRC_LogsNickServNoticesWithoutFormatting(t *testing.T) {
	host, port, _ := fakeIRCServer(t, fakeServerOpts{
		nickServNotice: "You have regained control of \x02NekoNeko\x02 \x1fnow\x1f \x034red\x0f.",
	})
	var logs syncBuffer
	irc := NewIRC(IRCConfig{Host: host, Port: port, Nick: "NekoNeko", Channels: []string{"#nyaannounce"}}, zerolog.New(&logs))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	require.Eventually(t, func() bool { return strings.Contains(logs.String(), `"message":"nickserv"`) },
		5*time.Second, 10*time.Millisecond)
	assert.Contains(t, logs.String(), `"notice":"You have regained control of NekoNeko now red."`)
	assert.NotContains(t, logs.String(), `\u0002`, "bold codes should be stripped")
	assert.NotContains(t, logs.String(), `\u001f`, "underline codes should be stripped")
}

// privmsgs collects the PRIVMSGs the client sends to target until it has n,
// and reports whether it QUIT after them.
func privmsgs(t *testing.T, ctx context.Context, lines <-chan line, target string, n int, wantQuit bool) (msgs []string, quit bool) {
	t.Helper()
	collect(t, ctx, lines, func(ls []line) bool {
		if len(ls) > 0 {
			switch l := ls[len(ls)-1].text; {
			case strings.HasPrefix(l, "PRIVMSG "+target+" "):
				msgs = append(msgs, strings.TrimPrefix(l, "PRIVMSG "+target+" "))
			case strings.HasPrefix(l, "QUIT"):
				quit = true
			}
		}
		return len(msgs) >= n && (quit || !wantQuit)
	})
	return msgs, quit
}

func TestIRC_HoldsMessagesUntilReconnected(t *testing.T) {
	host, port, lines := fakeIRCServer(t, fakeServerOpts{dropAfterJoin: true})
	var logs syncBuffer
	irc := NewIRC(IRCConfig{Host: host, Port: port, Nick: "neko", Channels: []string{"#nyaannounce"}},
		zerolog.New(&logs))
	irc.conn.ReconnectFreq = 300 * time.Millisecond
	irc.reconnectPoll = 20 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	// The server drops us after our first JOIN; queue messages while we're
	// waiting to reconnect.
	collect(t, ctx, lines, func(ls []line) bool {
		return len(ls) > 0 && ls[len(ls)-1].text == "JOIN #nyaannounce"
	})
	require.Eventually(t, func() bool { return !irc.conn.Connected() }, 5*time.Second, 5*time.Millisecond)
	irc.Say("#nyaannounce", "one")
	irc.Say("#nyaannounce", "two")

	msgs, _ := privmsgs(t, ctx, lines, "#nyaannounce", 2, false)
	assert.Equal(t, []string{"one", "two"}, msgs)
	assert.Contains(t, logs.String(), "holding messages until it reconnects")
	assert.NotContains(t, logs.String(), "dropping")
}

func TestIRC_SendsQueuedMessagesBeforeQuitting(t *testing.T) {
	host, port, lines := fakeIRCServer(t, fakeServerOpts{})
	irc := NewIRC(IRCConfig{Host: host, Port: port, Nick: "neko", Channels: []string{"#nyaannounce"}}, zerolog.Nop())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		irc.Run(ctx)
		close(done)
	}()

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer waitCancel()
	collect(t, waitCtx, lines, func(ls []line) bool {
		return len(ls) > 0 && ls[len(ls)-1].text == "JOIN #nyaannounce"
	})
	require.Eventually(t, irc.conn.Connected, 5*time.Second, 5*time.Millisecond)

	// Shut down with a backlog still queued: it's sent, then we QUIT.
	for _, m := range []string{"one", "two", "three"} {
		irc.Say("#nyaannounce", m)
	}
	cancel()

	msgs, quit := privmsgs(t, waitCtx, lines, "#nyaannounce", 3, true)
	assert.Equal(t, []string{"one", "two", "three"}, msgs)
	assert.True(t, quit)
	select {
	case <-done:
	case <-waitCtx.Done():
		t.Fatal("Run didn't return after QUIT")
	}
}

func TestIRC_ShutdownGivesUpOnBacklogAfterFlushTimeout(t *testing.T) {
	host, port, lines := fakeIRCServer(t, fakeServerOpts{})
	var logs syncBuffer
	irc := NewIRC(IRCConfig{Host: host, Port: port, Nick: "neko", Channels: []string{"#nyaannounce"}},
		zerolog.New(&logs))
	irc.flushTimeout = 1500 * time.Millisecond
	dropped := testutil.ToFloat64(metrics.IRCDropped.WithLabelValues("shutdown"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go irc.Run(ctx)

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer waitCancel()
	collect(t, waitCtx, lines, func(ls []line) bool {
		return len(ls) > 0 && ls[len(ls)-1].text == "JOIN #nyaannounce"
	})
	require.Eventually(t, irc.conn.Connected, 5*time.Second, 5*time.Millisecond)

	// At one message a second, 1.5s fits two of these five.
	for _, m := range []string{"1", "2", "3", "4", "5"} {
		irc.Say("#nyaannounce", m)
	}
	start := time.Now()
	cancel()

	msgs, quit := privmsgs(t, waitCtx, lines, "#nyaannounce", 0, true)
	assert.True(t, quit)
	assert.Equal(t, []string{"1", "2"}, msgs)
	assert.Less(t, time.Since(start), 3*time.Second, "should QUIT soon after the flush timeout")
	assert.Contains(t, logs.String(), `"dropped":3`)
	assert.Equal(t, 3.0, testutil.ToFloat64(metrics.IRCDropped.WithLabelValues("shutdown"))-dropped)
}

func TestIRC_DisconnectedFor(t *testing.T) {
	host, port, _ := fakeIRCServer(t, fakeServerOpts{})
	irc := NewIRC(IRCConfig{Host: host, Port: port, Nick: "neko", Channels: []string{"#nyaannounce"}}, zerolog.Nop())

	time.Sleep(10 * time.Millisecond)
	assert.Greater(t, irc.DisconnectedFor(), time.Duration(0), "down from startup until the first connect")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)
	require.Eventually(t, func() bool { return irc.DisconnectedFor() == 0 }, 5*time.Second, 5*time.Millisecond)
}

func TestIRC_DisconnectedFor_CountsFromTheDrop(t *testing.T) {
	host, port, lines := fakeIRCServer(t, fakeServerOpts{dropAfterJoin: true})
	irc := NewIRC(IRCConfig{Host: host, Port: port, Nick: "neko", Channels: []string{"#nyaannounce"}}, zerolog.Nop())
	irc.conn.ReconnectFreq = time.Hour // stay down after the drop

	// Start well after NewIRC, so a count from startup would be obvious.
	const startDelay = 300 * time.Millisecond
	time.Sleep(startDelay)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	// We JOIN once connected; the server then drops us.
	collect(t, ctx, lines, func(ls []line) bool {
		return len(ls) > 0 && ls[len(ls)-1].text == "JOIN #nyaannounce"
	})
	require.Eventually(t, func() bool { return irc.DisconnectedFor() > 0 }, 5*time.Second, 5*time.Millisecond)
	assert.Less(t, irc.DisconnectedFor(), startDelay, "counts from the drop, not from startup")
}

func TestIRCSay_DropsWhenQueueFull(t *testing.T) {
	irc := NewIRC(IRCConfig{Host: "localhost", Port: "6667", Nick: "neko", Channels: []string{"#nyaannounce"}}, zerolog.Nop())
	dropped := testutil.ToFloat64(metrics.IRCDropped.WithLabelValues("queue_full"))
	for range sendQueueSize + 10 {
		irc.Say("#nyaannounce", "hi")
	}
	assert.Len(t, irc.queue, sendQueueSize, "Say must never block, even with nothing draining the queue")
	assert.Equal(t, sendQueueSize, irc.QueueLen())
	assert.Equal(t, 10.0, testutil.ToFloat64(metrics.IRCDropped.WithLabelValues("queue_full"))-dropped)
}

func TestIRC_LogsChanServNotices(t *testing.T) {
	host, port, _ := fakeIRCServer(t, fakeServerOpts{chanServNotice: "Channel \x02#nyaannounce\x02 isn't registered."})
	var logs syncBuffer
	irc := NewIRC(IRCConfig{Host: host, Port: port, Nick: "NekoNeko", Channels: []string{"#nyaannounce"}}, zerolog.New(&logs))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	require.Eventually(t, func() bool { return strings.Contains(logs.String(), `"message":"chanserv"`) },
		5*time.Second, 10*time.Millisecond)
	assert.Contains(t, logs.String(), `"notice":"Channel #nyaannounce isn't registered."`)
}

func TestIRC_WarnsWhenServerRefusesMessage(t *testing.T) {
	host, port, _ := fakeIRCServer(t, fakeServerOpts{refuseTarget: "#subsplease"})
	refused := testutil.ToFloat64(metrics.IRCRefused.WithLabelValues("404"))
	var logs syncBuffer
	irc := NewIRC(IRCConfig{Host: host, Port: port, Nick: "NekoNeko", Channels: []string{"#nyaannounce"}}, zerolog.New(&logs))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)
	irc.Say("#subsplease", "[Release] something")

	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "irc refused message") },
		5*time.Second, 10*time.Millisecond)
	assert.Contains(t, logs.String(), `"level":"warn"`)
	assert.Contains(t, logs.String(), `"code":"404"`)
	assert.Contains(t, logs.String(), `"target":"#subsplease"`)
	assert.Contains(t, logs.String(), `"reason":"Cannot send to channel"`)
	assert.Equal(t, 1.0, testutil.ToFloat64(metrics.IRCRefused.WithLabelValues("404"))-refused)
}

func TestIRC_DebugLogsTrafficWithoutSecrets(t *testing.T) {
	host, port, _ := fakeIRCServer(t, fakeServerOpts{})
	var logs syncBuffer
	irc := NewIRC(IRCConfig{
		Host: host, Port: port, Nick: "NekoNeko", Channels: []string{"#nyaannounce"},
		Password: "znc-user:znc-secret", NickServPassword: "hunter2",
	}, zerolog.New(&logs).Level(zerolog.DebugLevel))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)
	irc.Say("#nyaannounce", "hello \x02world\x02")

	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), `"line":"PRIVMSG #nyaannounce :hello world"`)
	}, 5*time.Second, 10*time.Millisecond, "outgoing message should be logged (formatting stripped)")
	out := logs.String()

	assert.Contains(t, out, `"dir":"in","line":":fake 001 NekoNeko :welcome"`, "incoming lines are logged")
	assert.Contains(t, out, `"dir":"out","line":"PASS ***"`, "server password is masked")
	assert.Contains(t, out, `"line":"PRIVMSG NickServ :IDENTIFY ***"`, "NickServ password is masked")
	assert.NotContains(t, out, "hunter2")
	assert.NotContains(t, out, "znc-secret")
	assert.NotContains(t, out, `"line":"NICK `, "nick changes are left out")
	assert.NotContains(t, out, `"line":"JOIN `, "joins are left out")
}

func TestIRC_NoTrafficLogAboveDebug(t *testing.T) {
	host, port, lines := fakeIRCServer(t, fakeServerOpts{})
	var logs syncBuffer
	irc := NewIRC(IRCConfig{Host: host, Port: port, Nick: "NekoNeko", Channels: []string{"#nyaannounce"}},
		zerolog.New(&logs).Level(zerolog.InfoLevel))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	collect(t, ctx, lines, func(ls []line) bool {
		return len(ls) > 0 && strings.HasPrefix(ls[len(ls)-1].text, "JOIN ")
	})
	time.Sleep(100 * time.Millisecond)
	assert.NotContains(t, logs.String(), "irc traffic")
}

// newChannelTestIRC returns a client with channel-keeping timings shrunk
// for tests.
func newChannelTestIRC(host, port string, channels ...string) *IRC {
	irc := NewIRC(IRCConfig{Host: host, Port: port, Nick: "NekoNeko", Channels: channels}, zerolog.Nop())
	irc.channelCheckInterval = 100 * time.Millisecond
	irc.kickRejoinDelay = 200 * time.Millisecond
	return irc
}

// joins collects the client's JOIN lines until n have been seen.
func joins(t *testing.T, ctx context.Context, lines <-chan line, n int) []line {
	t.Helper()
	var got []line
	collect(t, ctx, lines, func(ls []line) bool {
		if len(ls) > 0 && strings.HasPrefix(ls[len(ls)-1].text, "JOIN ") {
			got = append(got, ls[len(ls)-1])
		}
		return len(got) == n
	})
	return got
}

func TestIRC_JoinsEveryChannel(t *testing.T) {
	host, port, lines := fakeIRCServer(t, fakeServerOpts{})
	irc := newChannelTestIRC(host, port, "#nyaannounce", "#subsplease")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	got := joins(t, ctx, lines, 2)
	assert.Equal(t, "JOIN #nyaannounce", got[0].text)
	assert.Equal(t, "JOIN #subsplease", got[1].text)

	// Once the server confirms them, the keeper knows it's in both and stops
	// rejoining.
	require.Eventually(t, func() bool { return len(irc.channels.missing()) == 0 }, 2*time.Second, 10*time.Millisecond)
	assert.Never(t, func() bool {
		select {
		case l := <-lines:
			return strings.HasPrefix(l.text, "JOIN ")
		default:
			return false
		}
	}, 400*time.Millisecond, 10*time.Millisecond, "no extra JOINs once we're in both")
}

func TestIRC_RejoinsAfterKick(t *testing.T) {
	host, port, lines := fakeIRCServer(t, fakeServerOpts{kickOnFirstJoin: true})
	irc := newChannelTestIRC(host, port, "#nyaannounce")
	kicks := testutil.ToFloat64(metrics.IRCKicks.WithLabelValues("#nyaannounce"))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	got := joins(t, ctx, lines, 2)
	assert.Equal(t, 1.0, testutil.ToFloat64(metrics.IRCKicks.WithLabelValues("#nyaannounce"))-kicks)
	assert.Equal(t, "JOIN #nyaannounce", got[1].text, "rejoined after the kick")
	assert.GreaterOrEqual(t, got[1].at.Sub(got[0].at), irc.kickRejoinDelay-20*time.Millisecond,
		"waited kickRejoinDelay before rejoining")
	require.Eventually(t, func() bool { return len(irc.channels.missing()) == 0 }, 2*time.Second, 10*time.Millisecond)
}

func TestIRC_RetriesRefusedJoin(t *testing.T) {
	// Banned for the first two attempts, then let in.
	host, port, lines := fakeIRCServer(t, fakeServerOpts{refuseJoins: 2})
	irc := newChannelTestIRC(host, port, "#nyaannounce")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	joins(t, ctx, lines, 3)
	require.Eventually(t, func() bool { return len(irc.channels.missing()) == 0 }, 2*time.Second, 10*time.Millisecond)
}

func TestChannelKeeper_KickBackoff(t *testing.T) {
	irc := NewIRC(IRCConfig{Host: "localhost", Port: "6667", Nick: "neko", Channels: []string{"#a"}}, zerolog.Nop())
	k := irc.channels

	// Repeated kicks double the wait, up to the cap.
	var delays []time.Duration
	for range 9 {
		delays = append(delays, k.kicked("#a"))
	}
	assert.Equal(t, []time.Duration{
		5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second,
		160 * time.Second, 5 * time.Minute, 5 * time.Minute, 5 * time.Minute,
	}, delays)

	// While waiting, the channel isn't joined; a kick long ago starts over.
	assert.Empty(t, k.missing(), "don't rejoin before the delay is up")
	k.kick["#a"] = kickState{last: time.Now().Add(-time.Hour), delay: 5 * time.Minute}
	assert.Equal(t, 5*time.Second, k.kicked("#a"))
}

func TestIRC_JoinsImmediatelyOnConnect(t *testing.T) {
	host, port, lines := fakeIRCServer(t, fakeServerOpts{})
	// Default timings: the periodic check is 30s away, so a JOIN within the
	// test can only come from connecting.
	irc := NewIRC(IRCConfig{Host: host, Port: port, Nick: "NekoNeko", Channels: []string{"#nyaannounce", "#subsplease"}}, zerolog.Nop())

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go irc.Run(ctx)

	got := joins(t, ctx, lines, 2)
	assert.Equal(t, "JOIN #nyaannounce", got[0].text)
	assert.Equal(t, "JOIN #subsplease", got[1].text)
}

func TestIRC_TracksChannelSize(t *testing.T) {
	host, port, _ := fakeIRCServer(t, fakeServerOpts{channelUsers: 41})
	var logs syncBuffer
	// Its own channel name: the metrics are global, and other tests' clients
	// report #nyaannounce.
	irc := NewIRC(IRCConfig{Host: host, Port: port, Nick: "NekoNeko", Channels: []string{"#SizeLive"}},
		zerolog.New(&logs))
	irc.channelSizeInterval = 150 * time.Millisecond
	users := func() float64 { return testutil.ToFloat64(metrics.IRCChannelUsers.WithLabelValues("#sizelive")) }

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	// Checked straight after joining...
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), `"users":41`) },
		5*time.Second, 10*time.Millisecond)
	assert.Contains(t, logs.String(), `"level":"info","channel":"#SizeLive","users":41,"message":"channel size"`)
	// ...then every channelSizeInterval, logging the change.
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), `"users":42,"change":1`) },
		5*time.Second, 10*time.Millisecond)
	assert.GreaterOrEqual(t, users(), 42.0)
}

func TestChannelKeeper_SizeOnlyForOurChannels(t *testing.T) {
	// Its own channel name: the metrics are global, and other tests' clients
	// report #nyaannounce.
	irc := newChannelTestIRC("localhost", "6667", "#SizeTest")
	irc.channels.sized("#elsewhere", 10)
	irc.channels.sized("#sizetest", 7)
	assert.Equal(t, 7.0, testutil.ToFloat64(metrics.IRCChannelUsers.WithLabelValues("#sizetest")))
	assert.NotContains(t, irc.channels.size, "#elsewhere")

	irc.channels.set("#SizeTest", false)
	assert.False(t, metrics.IRCChannelUsers.DeleteLabelValues("#sizetest"),
		"no size while we're out of the channel: the series should already be gone")
}

// countLists counts the LIST commands the client sent.
func countLists(ls []line) int {
	n := 0
	for _, l := range ls {
		if strings.HasPrefix(l.text, "LIST ") {
			n++
		}
	}
	return n
}

func TestIRC_RetriesRefusedList(t *testing.T) {
	host, port, _ := fakeIRCServer(t, fakeServerOpts{channelUsers: 12, refuseLists: 2})
	var logs syncBuffer
	irc := NewIRC(IRCConfig{Host: host, Port: port, Nick: "NekoNeko", Channels: []string{"#RetryList"}},
		zerolog.New(&logs))
	irc.listRetryDelay = 50 * time.Millisecond
	refused := testutil.ToFloat64(metrics.IRCRefused.WithLabelValues("263"))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	require.Eventually(t, func() bool { return strings.Contains(logs.String(), `"users":12`) },
		5*time.Second, 10*time.Millisecond, "the third LIST gets through")
	assert.Equal(t, 12.0, testutil.ToFloat64(metrics.IRCChannelUsers.WithLabelValues("#retrylist")))
	assert.Equal(t, 2.0, testutil.ToFloat64(metrics.IRCRefused.WithLabelValues("263"))-refused)
	assert.NotContains(t, logs.String(), "keeps refusing")
}

func TestIRC_GivesUpOnListUntilTheNextCheck(t *testing.T) {
	host, port, lines := fakeIRCServer(t, fakeServerOpts{refuseLists: 1000})
	var logs syncBuffer
	irc := NewIRC(IRCConfig{Host: host, Port: port, Nick: "NekoNeko", Channels: []string{"#GiveUp"}},
		zerolog.New(&logs))
	irc.listRetryDelay = 20 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	got := collect(t, ctx, lines, func(ls []line) bool { return countLists(ls) == 1+maxListRetries })
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "keeps refusing LIST") },
		5*time.Second, 10*time.Millisecond)
	// No more LISTs until the next round (channelSizeInterval, 5 minutes).
	time.Sleep(200 * time.Millisecond)
	for more := true; more; {
		select {
		case l := <-lines:
			got = append(got, l)
		default:
			more = false
		}
	}
	assert.Equal(t, 1+maxListRetries, countLists(got))
	assert.Equal(t, 1, strings.Count(logs.String(), "keeps refusing LIST"))
}

func TestIRC_ChannelGaugesClearOnDisconnect(t *testing.T) {
	host, port, lines := fakeIRCServer(t, fakeServerOpts{dropOnList: true})
	irc := NewIRC(IRCConfig{Host: host, Port: port, Nick: "NekoNeko", Channels: []string{"#DropTest"}}, zerolog.Nop())
	irc.conn.ReconnectFreq = time.Minute // stay disconnected for the test

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go irc.Run(ctx)

	// The client LISTs once it's marked the channel joined; the server
	// hangs up on that.
	collect(t, ctx, lines, func(ls []line) bool { return countLists(ls) == 1 })
	require.Eventually(t, func() bool { return irc.DisconnectedFor() > 0 && !irc.Connected() }, 5*time.Second, 5*time.Millisecond)
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(metrics.IRCChannelJoined.WithLabelValues("#droptest")) == 0
	}, time.Second, 5*time.Millisecond, "not in the channel while disconnected")
}
