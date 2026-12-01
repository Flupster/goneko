// Package announce formats releases and sends them to IRC (or the console).
package announce

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog"

	"goneko/internal/nyaa"
)

// Sender delivers a message to an IRC target.
type Sender interface {
	Say(target, message string)
}

// Console is a Sender that only prints; used for --dry-run.
type Console struct{}

func (Console) Say(target, message string) {
	fmt.Printf("[dry-run] %s: %s\n", target, message)
}

type Announcer struct {
	Sender  Sender
	Channel string
	Log     zerolog.Logger
}

// AutobrrPattern is how autobrr parses #nyaannounce, copied verbatim from
// https://github.com/autobrr/autobrr/blob/develop/internal/indexer/definitions/nyaa.yaml
// Every channel announcement must parse with it, or autobrr users miss it.
var AutobrrPattern = regexp.MustCompile(`\[(?P<category>.*)\] - (?P<releaseName>.*) - \((?P<torrentSize>\d+\.?\d*[KMGTP]?iB)\) - (?P<baseUrl>https?:\/\/.*\/)view\/(?P<torrentId>\d+)\/torrent\s*(?P<tags>trusted|remake|batch)?`)

// ParseAnnounce parses an announcement the way autobrr does. ok is false
// unless the pattern matches the whole line (autobrr would silently ignore
// any leftover text, so we treat it as a mistake).
func ParseAnnounce(line string) (fields map[string]string, ok bool) {
	m := AutobrrPattern.FindStringSubmatchIndex(line)
	if m == nil || m[0] != 0 || m[1] != len(line) {
		return nil, false
	}
	fields = map[string]string{}
	for i, name := range AutobrrPattern.SubexpNames() {
		if name != "" && m[2*i] >= 0 {
			fields[name] = line[m[2*i]:m[2*i+1]]
		}
	}
	return fields, true
}

// Release announces a newly seen release to every configured target. It
// returns an error (and sends nothing to the channel) if the announcement
// wouldn't parse correctly in autobrr.
func (a *Announcer) Release(r nyaa.Release) error {
	err := a.nyaa(r)
	a.subsPlease(r)
	return err
}

// tag is the single tag autobrr's pattern allows. A nyaa row only ever has
// one of these (they're its row colour), so this just picks it.
func tag(r nyaa.Release) string {
	switch {
	case r.Trusted:
		return "trusted"
	case r.Remake:
		return "remake"
	case r.Batch:
		return "batch"
	}
	return ""
}

func (a *Announcer) nyaa(r nyaa.Release) error {
	t := tag(r)
	msg := strings.TrimSpace(fmt.Sprintf("[%s] - %s - (%s) - %s/view/%d/torrent %s",
		r.Category, r.Title, HumanBytes(r.Size), nyaa.BaseURL, r.ID, t))

	// Parse it back exactly like autobrr will. A line that doesn't match is
	// useless to autobrr users, and a line break could inject IRC commands,
	// so those are never sent.
	f, ok := ParseAnnounce(msg)
	if !ok || strings.ContainsAny(msg, "\r\n") {
		return fmt.Errorf("release %d: announcement doesn't match autobrr's nyaa pattern, not sending: %q", r.ID, msg)
	}

	// It matches, but autobrr's category group is greedy, so a title like
	// "[Group] - Show" gets split in the wrong place. The line is still right
	// for people reading the channel, so send it and flag the misparse.
	var wrong []string
	for field, want := range map[string]string{
		"category":    r.Category,
		"releaseName": r.Title,
		"torrentId":   strconv.FormatInt(r.ID, 10),
		"tags":        t,
	} {
		if f[field] != want {
			wrong = append(wrong, field)
		}
	}
	if len(wrong) > 0 {
		slices.Sort(wrong)
		a.Log.Warn().Int64("id", r.ID).Strs("fields", wrong).Str("autobrr_category", f["category"]).
			Str("autobrr_release", f["releaseName"]).Msg("autobrr will misread this announcement")
	}

	a.Sender.Say(a.Channel, msg)
	return nil
}

func (a *Announcer) subsPlease(r nyaa.Release) {
	if !strings.Contains(r.Title, "[SubsPlease]") {
		return
	}
	if !r.Trusted {
		a.Log.Warn().Int64("id", r.ID).Msg("untrusted subsplease release")
		return
	}
	size := strings.Replace(HumanBytes(r.Size), "i", "", 1)
	msg := fmt.Sprintf("[Release] %s (%s) - %s/view/%d - %s/view/%d/torrent",
		r.Title, size, nyaa.BaseURL, r.ID, nyaa.BaseURL, r.ID)
	a.Sender.Say("#subsplease", msg)
}

// HumanBytes formats a size like the old TS bytesToHumanReadable, e.g.
// "1.50GiB", except that it starts at KiB ("0.01KiB" rather than
// "10.00Bytes"): autobrr's pattern only accepts sizes ending in "iB".
func HumanBytes(n int64) string {
	units := []string{"KiB", "MiB", "GiB", "TiB"}
	f := float64(n) / 1024
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	return fmt.Sprintf("%.2f%s", f, units[i])
}
