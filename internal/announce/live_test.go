package announce

// Live tests run the real IRC client against the local Rizon-like dev network
// (dev/irc: plexus4 + Anope) in #nyaannounce, so you can watch them from
// HexChat. They're skipped unless IRC_TEST_ADDR is set:
//
//	docker compose -f docker-compose.dev.yml up -d --build
//	IRC_TEST_ADDR=127.0.0.1:6667 go test -count=1 -v -run Live ./internal/announce
//
// They use their own nicks (NekoLive, NekoTest), so they don't fight a bot
// that's already running as NekoNeko. Never point IRC_TEST_ADDR at Rizon.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goneko/internal/nyaa"
)

const (
	liveChannel = "#nyaannounce"
	// liveNick is registered with NickServ by the recovery test. The password
	// only exists on the local dev network.
	liveNick     = "NekoTest"
	liveNickPass = "nekotest-dev-only"

	// liveAdmin founded liveChannel: dev/irc/seed/seed.py registers both on
	// every start of the dev network. It can kick through ChanServ.
	liveAdmin     = "NekoAdmin"
	liveAdminPass = "nekoadmin-dev-only"
)

func liveAddr(t *testing.T) (host, port string) {
	t.Helper()
	addr := os.Getenv("IRC_TEST_ADDR")
	if addr == "" {
		t.Skip("IRC_TEST_ADDR not set (see live_test.go)")
	}
	host, port, err := net.SplitHostPort(addr)
	require.NoError(t, err, "IRC_TEST_ADDR should look like 127.0.0.1:6667")
	return host, port
}

// liveClient is a minimal raw IRC client used to watch the channel and to
// play the nick thief.
type liveClient struct {
	t     *testing.T
	nick  string
	conn  net.Conn
	lines chan string
	// readErr is why the connection stopped, if it wasn't us closing it. Set
	// before lines is closed, so it's safe to read once lines is closed.
	readErr error
}

// dialLive connects and registers nick. Rizon's plexus config refuses a
// second connection from the same IP within a second ("Trying to reconnect
// too fast"), and everything local, HexChat included, shares the Docker
// gateway IP, so a refused attempt is retried.
func dialLive(t *testing.T, host, port, nick string) *liveClient {
	t.Helper()
	for attempt := 1; attempt <= 5; attempt++ {
		if c := tryDialLive(t, host, port, nick); c != nil {
			t.Cleanup(c.quit)
			return c
		}
		t.Logf("%s: server refused the connection (attempt %d), retrying", nick, attempt)
		time.Sleep(2 * time.Second)
	}
	t.Fatalf("%s: couldn't connect after 5 attempts", nick)
	return nil
}

// tryDialLive returns nil if the server closed the connection before
// welcoming us (the reconnect throttle).
func tryDialLive(t *testing.T, host, port, nick string) *liveClient {
	t.Helper()
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), 5*time.Second)
	require.NoError(t, err)
	c := &liveClient{t: t, nick: nick, conn: conn, lines: make(chan string, 256)}

	go func() {
		defer close(c.lines)
		sc := bufio.NewScanner(conn)
		for sc.Scan() {
			line := sc.Text()
			if token, ok := strings.CutPrefix(line, "PING "); ok {
				c.send("PONG " + token)
				continue
			}
			select {
			case c.lines <- line:
			default: // nobody's reading; drop rather than block the socket
			}
		}
		// Keep the real reason a read failed; our own Close at cleanup isn't one.
		if err := sc.Err(); err != nil && !errors.Is(err, net.ErrClosed) {
			c.readErr = err
		}
	}()

	c.send("NICK " + nick)
	c.send("USER " + nick + " 0 * :goneko live test")
	deadline := time.After(15 * time.Second)
	for {
		select {
		case l, ok := <-c.lines:
			if !ok || strings.HasPrefix(l, "ERROR ") {
				conn.Close()
				return nil
			}
			require.NotContains(t, l, " 433 ", "nick %s is already in use", nick)
			if strings.Contains(l, " 001 ") {
				return c
			}
		case <-deadline:
			conn.Close()
			t.Fatalf("%s: timed out waiting for welcome", nick)
		}
	}
}

// newLiveBot is the real IRC client under test. It retries a refused
// connection after 2s rather than the usual 15s, so the reconnect throttle
// can't push it past the tests' timeouts.
func newLiveBot(cfg IRCConfig) *IRC {
	bot := NewIRC(cfg, zerolog.Nop())
	bot.conn.ReconnectFreq = 2 * time.Second
	return bot
}

func (c *liveClient) send(line string) { _, _ = c.conn.Write([]byte(line + "\r\n")) }

func (c *liveClient) quit() {
	c.send("QUIT :live test done")
	time.Sleep(100 * time.Millisecond)
	c.conn.Close()
}

// expect reads lines until match returns true, failing after timeout.
func (c *liveClient) expect(timeout time.Duration, what string, match func(string) bool) string {
	c.t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case l, ok := <-c.lines:
			require.True(c.t, ok, "%s: connection closed while waiting for %s (read error: %v)", c.nick, what, c.readErr)
			if match(l) {
				return l
			}
		case <-deadline:
			c.t.Fatalf("%s: timed out waiting for %s", c.nick, what)
		}
	}
}

func (c *liveClient) join(channel string) {
	c.t.Helper()
	c.send("JOIN " + channel)
	c.expect(5*time.Second, "join "+channel, func(l string) bool {
		return strings.Contains(l, " JOIN ") && strings.Contains(l, channel) && strings.HasPrefix(l, ":"+c.nick+"!")
	})
}

func (c *liveClient) say(channel, msg string) { c.send("PRIVMSG " + channel + " :" + msg) }

func TestLive_Announcements(t *testing.T) {
	host, port := liveAddr(t)

	watcher := dialLive(t, host, port, fmt.Sprintf("NekoWatch%03d", rand.IntN(1000)))
	watcher.join(liveChannel)

	bot := newLiveBot(IRCConfig{Host: host, Port: port, Nick: "NekoLive", Channels: []string{liveChannel}})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go bot.Run(ctx)

	// Wait until the bot is in the channel, then announce some fake releases
	// exactly the way the scraper does.
	watcher.expect(15*time.Second, "bot join", func(l string) bool {
		return strings.HasPrefix(l, ":NekoLive!") && strings.Contains(l, " JOIN ")
	})
	ann := &Announcer{Sender: bot, Channel: liveChannel, Log: zerolog.Nop()}
	for i := 1; i <= 3; i++ {
		ann.Release(nyaa.Release{
			ID:       int64(i),
			Category: "Live test",
			Title:    fmt.Sprintf("[live test] sample release %d of 3", i),
			Size:     int64(i) << 30,
			Trusted:  i == 2,
		})
	}

	var got []time.Time
	for i := 1; i <= 3; i++ {
		l := watcher.expect(10*time.Second, fmt.Sprintf("announcement %d", i), func(l string) bool {
			return strings.HasPrefix(l, ":NekoLive!") && strings.Contains(l, "PRIVMSG "+liveChannel+" :")
		})
		assert.Contains(t, l, fmt.Sprintf("[live test] sample release %d of 3", i))
		// What arrived over IRC must still be something autobrr can parse.
		text := l[strings.Index(l, " :")+2:]
		_, ok := ParseAnnounce(text)
		assert.True(t, ok, "autobrr's pattern doesn't match %q", text)
		got = append(got, time.Now())
	}
	for i := 1; i < len(got); i++ {
		assert.GreaterOrEqual(t, got[i].Sub(got[i-1]), sendInterval-150*time.Millisecond, "messages should be rate limited")
	}
}

// ensureLiveNickRegistered registers liveNick with NickServ if it isn't yet.
func ensureLiveNickRegistered(t *testing.T, host, port string) {
	t.Helper()
	c := dialLive(t, host, port, liveNick)
	c.send("PRIVMSG NickServ :REGISTER " + liveNickPass)
	// Anope's two replies (ns_register.cpp): "Nickname X registered." and
	// "Nickname X is already registered!". Matching those exactly skips the
	// "This nickname is registered and has protection" notice sent on connect.
	reply := c.expect(10*time.Second, "NickServ REGISTER reply", func(l string) bool {
		return strings.HasPrefix(l, ":NickServ!") &&
			(strings.Contains(l, "registered.") || strings.Contains(l, "is already registered!"))
	})
	t.Logf("NickServ: %s", reply[strings.LastIndex(reply, " :")+2:])
	c.quit()
}

func TestLive_NickRecovery(t *testing.T) {
	host, port := liveAddr(t)
	ensureLiveNickRegistered(t, host, port)

	// Someone (not identified) takes the bot's nick and sits in the channel.
	thief := dialLive(t, host, port, liveNick)
	thief.join(liveChannel)
	thief.say(liveChannel, "(live test) I'm squatting on "+liveNick+", the bot should take it back")

	bot := newLiveBot(IRCConfig{
		Host: host, Port: port, Nick: liveNick, NickServPassword: liveNickPass, Channels: []string{liveChannel},
	})
	bot.nickCheckInterval = 2 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	go bot.Run(ctx)

	// NickServ RECOVER should rename the thief to a Guest nick...
	renamed := thief.expect(20*time.Second, "being renamed by NickServ", func(l string) bool {
		return strings.HasPrefix(l, ":"+liveNick+"!") && strings.Contains(l, " NICK ")
	})
	t.Logf("thief: %s", renamed)
	assert.Contains(t, renamed, "Guest")

	// ...and the bot should end up on its own nick.
	require.Eventually(t, func() bool { return bot.conn.CurrentNick() == liveNick }, 10*time.Second, 100*time.Millisecond)

	bot.Say(liveChannel, "(live test) nick recovery worked, I'm "+liveNick+" again")
	time.Sleep(2 * sendInterval) // let the rate-limited send go out before we quit
}

func TestLive_RejoinsAfterKick(t *testing.T) {
	host, port := liveAddr(t)

	// The channel founder, to do the kicking (through ChanServ).
	admin := dialLive(t, host, port, liveAdmin)
	admin.send("PRIVMSG NickServ :IDENTIFY " + liveAdmin + " " + liveAdminPass)
	admin.expect(10*time.Second, "NickServ IDENTIFY reply", func(l string) bool {
		return strings.HasPrefix(l, ":NickServ!") && strings.Contains(l, "Password accepted")
	})
	admin.join(liveChannel)

	bot := newLiveBot(IRCConfig{Host: host, Port: port, Nick: "NekoKeep", Channels: []string{liveChannel, SubsPleaseChannel}})
	bot.kickRejoinDelay = 2 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	go bot.Run(ctx)

	// It joins both of its channels on connect.
	admin.expect(15*time.Second, "bot join", func(l string) bool {
		return strings.HasPrefix(l, ":NekoKeep!") && strings.Contains(l, " JOIN ")
	})
	require.Eventually(t, func() bool { return len(bot.channels.missing()) == 0 }, 10*time.Second, 100*time.Millisecond,
		"bot should be in %s and %s", liveChannel, SubsPleaseChannel)

	admin.send("PRIVMSG ChanServ :KICK " + liveChannel + " NekoKeep (live test) the bot should come back")
	admin.expect(10*time.Second, "the kick", func(l string) bool {
		return strings.Contains(l, " KICK "+liveChannel+" NekoKeep ")
	})
	kickedAt := time.Now()
	admin.expect(15*time.Second, "bot rejoining", func(l string) bool {
		return strings.HasPrefix(l, ":NekoKeep!") && strings.Contains(l, " JOIN ")
	})
	assert.GreaterOrEqual(t, time.Since(kickedAt), bot.kickRejoinDelay-200*time.Millisecond, "waited before rejoining")

	bot.Say(liveChannel, "(live test) kicked and rejoined")
	time.Sleep(2 * sendInterval) // let the rate-limited send go out before we quit
}
