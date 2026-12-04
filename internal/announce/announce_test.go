package announce

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goneko/internal/nyaa"
	"goneko/internal/testfixture"
)

type sent struct{ target, msg string }

type fakeSender struct{ msgs []sent }

func (f *fakeSender) Say(target, msg string) { f.msgs = append(f.msgs, sent{target, msg}) }

func newTestAnnouncer() (*Announcer, *fakeSender) {
	s := &fakeSender{}
	return &Announcer{Sender: s, Channel: "#nyaannounce", Log: zerolog.Nop()}, s
}

// requireAutobrrParses asserts line parses with autobrr's nyaa pattern and
// returns the fields autobrr would extract.
func requireAutobrrParses(t *testing.T, line string) map[string]string {
	t.Helper()
	f, ok := ParseAnnounce(line)
	require.True(t, ok, "autobrr's pattern doesn't fully match %q", line)
	return f
}

func TestRelease_ChannelMessage(t *testing.T) {
	cases := []struct {
		name string
		r    nyaa.Release
		want string
		tag  string
	}{
		{
			name: "no tag",
			r:    nyaa.Release{ID: 1, Category: "Anime - Raw", Title: "Foo", Size: 1536},
			want: "[Anime - Raw] - Foo - (1.50KiB) - https://nyaa.si/view/1/torrent",
		},
		{
			name: "trusted",
			r:    nyaa.Release{ID: 2, Category: "Anime - Raw", Title: "Bar", Size: 1 << 30, Trusted: true},
			want: "[Anime - Raw] - Bar - (1.00GiB) - https://nyaa.si/view/2/torrent trusted",
			tag:  "trusted",
		},
		{
			name: "only one tag even if several are set",
			r:    nyaa.Release{ID: 3, Category: "Anime - Raw", Title: "Baz", Size: 1 << 30, Trusted: true, Remake: true, Batch: true},
			want: "[Anime - Raw] - Baz - (1.00GiB) - https://nyaa.si/view/3/torrent trusted",
			tag:  "trusted",
		},
		{
			name: "under 1 KiB is still shown in KiB",
			r:    nyaa.Release{ID: 4, Category: "Anime - Raw", Title: "Tiny", Size: 10, Batch: true},
			want: "[Anime - Raw] - Tiny - (0.01KiB) - https://nyaa.si/view/4/torrent batch",
			tag:  "batch",
		},
		{
			name: "title containing the separators",
			r:    nyaa.Release{ID: 5, Category: "Anime - Raw", Title: "[G] Show - 01 - (720p) [ABCD].mkv", Size: 1 << 20, Remake: true},
			want: "[Anime - Raw] - [G] Show - 01 - (720p) [ABCD].mkv - (1.00MiB) - https://nyaa.si/view/5/torrent remake",
			tag:  "remake",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, s := newTestAnnouncer()
			require.NoError(t, a.Release(tc.r))
			assert.Equal(t, []sent{{"#nyaannounce", tc.want}}, s.msgs)

			f := requireAutobrrParses(t, tc.want)
			assert.Equal(t, tc.r.Category, f["category"])
			assert.Equal(t, tc.r.Title, f["releaseName"])
			assert.Equal(t, "https://nyaa.si/", f["baseUrl"])
			assert.Equal(t, strconv.FormatInt(tc.r.ID, 10), f["torrentId"])
			assert.Equal(t, tc.tag, f["tags"])
		})
	}
}

// The examples from autobrr's own nyaa.yaml tests, to prove our ParseAnnounce
// extracts what autobrr does.
func TestParseAnnounce_AutobrrExamples(t *testing.T) {
	cases := []struct {
		line string
		want map[string]string
	}{
		{
			"[Live Action - Raw] - 見て、お母さん、私は日本語が書けます！ - (220.30MiB) - https://nyaa.si/view/000000/torrent",
			map[string]string{"category": "Live Action - Raw", "releaseName": "見て、お母さん、私は日本語が書けます！", "torrentSize": "220.30MiB", "baseUrl": "https://nyaa.si/", "torrentId": "000000"},
		},
		{
			"[Anime - English-translated] - [GROUP] Woah [1080p BD AV1] - (3.60GiB) - https://nyaa.si/view/000001/torrent",
			map[string]string{"category": "Anime - English-translated", "releaseName": "[GROUP] Woah [1080p BD AV1]", "torrentSize": "3.60GiB", "baseUrl": "https://nyaa.si/", "torrentId": "000001"},
		},
		{
			"[Anime - English-translated] - [GROUP] Woah [1080p x265] - (123.23GiB) - https://nyaa.si/view/000002/torrent trusted",
			map[string]string{"category": "Anime - English-translated", "releaseName": "[GROUP] Woah [1080p x265]", "torrentSize": "123.23GiB", "baseUrl": "https://nyaa.si/", "torrentId": "000002", "tags": "trusted"},
		},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, requireAutobrrParses(t, tc.line))
	}
}

// Every release on the downloaded nyaa front page (see testfixture) must be
// sent and parse in autobrr. The only releases autobrr may read differently are ones whose
// title contains "] - ", which its greedy category group splits wrongly.
func TestRelease_EveryFixtureReleaseParsesInAutobrr(t *testing.T) {
	page := testfixture.NyaaIndex(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(page) }))
	defer srv.Close()
	client := nyaa.NewClient(zerolog.Nop(), "test")
	client.BaseURL = srv.URL
	releases, err := client.FetchList(context.Background(), 0)
	require.NoError(t, err)
	require.Len(t, releases, 75)

	misread := 0
	for _, r := range releases {
		a, s := newTestAnnouncer()
		require.NoError(t, a.Release(r), "release %d", r.ID)
		f := requireAutobrrParses(t, s.msgs[0].msg)
		assert.Equal(t, strconv.FormatInt(r.ID, 10), f["torrentId"], "release %d", r.ID)
		if f["releaseName"] != r.Title {
			misread++
			assert.Contains(t, r.Title, "] - ", "release %d misread for an unexpected reason: %+v", r.ID, f)
		}
	}
	t.Logf("%d of %d releases on the page are misread by autobrr's greedy category", misread, len(releases))
}

func TestRelease_WarnsWhenAutobrrWillMisread(t *testing.T) {
	var logs syncBuffer
	s := &fakeSender{}
	a := &Announcer{Sender: s, Channel: "#nyaannounce", Log: zerolog.New(&logs)}

	r := nyaa.Release{ID: 2192588, Category: "Anime - English-translated", Size: 1 << 30,
		Title: "[Doomdos] - Hi no Tori - S01E03 [Dub] [720p OV WEB-DL]"}
	require.NoError(t, a.Release(r))

	assert.Len(t, s.msgs, 1, "still sent: it's correct for people reading the channel")
	assert.Contains(t, logs.String(), "autobrr will misread this announcement")
	assert.Contains(t, logs.String(), `"fields":["category","releaseName"]`)
	assert.Contains(t, logs.String(), `"autobrr_category":"Anime - English-translated] - [Doomdos"`)
}

func TestRelease_RefusesWhatAutobrrCantParse(t *testing.T) {
	cases := map[string]nyaa.Release{
		// A line break would split the message (and could inject IRC commands).
		"newline in title": {ID: 1, Category: "Anime - Raw", Title: "Foo\r\nQUIT :bye", Size: 1 << 20},
		// Corrupt data: autobrr's torrentId is \d+, so a negative ID can't match.
		"negative id": {ID: -5, Category: "Anime - Raw", Title: "Foo", Size: 1 << 20},
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			a, s := newTestAnnouncer()
			err := a.Release(r)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "doesn't match autobrr's nyaa pattern")
			assert.Empty(t, s.msgs, "nothing should be sent to the channel")
		})
	}
}

func TestRelease_SubsPlease(t *testing.T) {
	r := nyaa.Release{
		ID:       2192591,
		Category: "Anime - English-translated",
		Title:    "[SubsPlease] Battle Spirits Re - Zekkai no Kuu - 09v2 (1080p) [1C3C1847].mkv",
		Size:     924005171,
		Trusted:  true,
	}

	a, s := newTestAnnouncer()
	require.NoError(t, a.Release(r))
	require.Len(t, s.msgs, 2)
	assert.Equal(t, sent{
		"#subsplease",
		"[Release] [SubsPlease] Battle Spirits Re - Zekkai no Kuu - 09v2 (1080p) [1C3C1847].mkv (881.20MB) - https://nyaa.si/view/2192591 - https://nyaa.si/view/2192591/torrent",
	}, s.msgs[1])

	t.Run("untrusted only goes to the main channel", func(t *testing.T) {
		r.Trusted = false
		a, s := newTestAnnouncer()
		require.NoError(t, a.Release(r))
		require.Len(t, s.msgs, 1)
		assert.Equal(t, "#nyaannounce", s.msgs[0].target)
	})
}

func TestHumanBytes(t *testing.T) {
	cases := map[int64]string{
		0:         "0.00KiB", // KiB is the smallest unit: autobrr needs "...iB"
		10:        "0.01KiB",
		1023:      "1.00KiB",
		1024:      "1.00KiB",
		1536:      "1.50KiB",
		241172480: "230.00MiB",
		1 << 40:   "1.00TiB",
		1 << 50:   "1024.00TiB", // TiB is the largest unit
	}
	// autobrr's torrentSize group, anchored.
	sizeRe := regexp.MustCompile(`^\d+\.?\d*[KMGTP]?iB$`)
	for in, want := range cases {
		got := HumanBytes(in)
		assert.Equal(t, want, got, "HumanBytes(%d)", in)
		assert.Regexp(t, sizeRe, got, "HumanBytes(%d) must fit autobrr's size pattern", in)
	}
}
