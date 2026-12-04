package announce

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"strings"

	"github.com/ergochat/irc-go/ircfmt"
	"github.com/ergochat/irc-go/ircmsg"
	"github.com/rs/zerolog"
)

// trafficSkip lists commands left out of the debug traffic log, to keep it
// readable: everyone's nick changes, joins and parts. Our own nick changes are
// still logged (at info) by the NICK callback in NewIRC.
var trafficSkip = map[string]bool{"NICK": true, "JOIN": true, "PART": true}

// dialer returns a DialContext for ircevent that connects (over TLS if
// tlsCfg isn't nil) and logs every IRC line in and out at debug level, with
// secrets replaced by "***". The logging wraps the TLS connection, so it
// sees the lines, not the encrypted bytes.
func dialer(log zerolog.Logger, tlsCfg *tls.Config, secrets ...string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	var redact []string
	for _, s := range secrets {
		if s != "" {
			redact = append(redact, s, "***")
		}
	}
	replacer := strings.NewReplacer(redact...)

	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if tlsCfg != nil {
			tc := tls.Client(conn, tlsCfg)
			if err := tc.HandshakeContext(ctx); err != nil {
				conn.Close()
				return nil, fmt.Errorf("tls: %w", err)
			}
			conn = tc
		}
		return &trafficConn{
			Conn: conn,
			in:   lineLogger{log: log, dir: "in", redact: replacer},
			out:  lineLogger{log: log, dir: "out", redact: replacer},
		}, nil
	}
}

// trafficConn logs complete lines as they pass through. ircevent reads from
// one goroutine and writes from another, so in and out never share state.
type trafficConn struct {
	net.Conn
	in, out lineLogger
}

func (c *trafficConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.in.feed(p[:n])
	return n, err
}

func (c *trafficConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.out.feed(p[:n])
	return n, err
}

// lineLogger collects bytes into IRC lines (which can arrive split across
// reads) and logs each finished one.
type lineLogger struct {
	log    zerolog.Logger
	dir    string
	redact *strings.Replacer
	buf    []byte
}

func (l *lineLogger) feed(p []byte) {
	if l.log.GetLevel() > zerolog.DebugLevel || zerolog.GlobalLevel() > zerolog.DebugLevel {
		return
	}
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			return
		}
		line := strings.TrimRight(string(l.buf[:i]), "\r")
		l.buf = l.buf[i+1:]
		l.logLine(line)
	}
}

func (l *lineLogger) logLine(line string) {
	if line == "" {
		return
	}
	if msg, err := ircmsg.ParseLine(line); err == nil && trafficSkip[msg.Command] {
		return
	}
	l.log.Debug().Str("dir", l.dir).Str("line", ircfmt.Strip(l.redact.Replace(line))).Msg("irc traffic")
}
