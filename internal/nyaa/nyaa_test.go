package nyaa

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goneko/internal/metrics"
	"goneko/internal/testfixture"
)

// sampleRows is nyaa's listing markup, kept small and inline so the
// exact-value tests don't depend on whatever is on the front page today:
//
//  1. a real row copied from nyaa.si on 2026-12-01 (a remake)
//  2. a trusted row with a comments link before the title (the parser must
//     take the title link, not the comment count)
//  3. a plain row with a size in Bytes
const sampleRows = `
<tr class="danger">
	<td>
		<a href="/?c=1_2" title="Anime - English-translated">
			<img src="/static/img/icons/nyaa/1_2.png" alt="Anime - English-translated" class="category-icon">
		</a>
	</td>
	<td colspan="2">
		<a href="/view/2192603" title="[ASW] Choujun! Choujou-senpai - 09v2 [1080p HEVC x265 10Bit][AAC]">[ASW] Choujun! Choujou-senpai - 09v2 [1080p HEVC x265 10Bit][AAC]</a>
	</td>
	<td class="text-center">
		<a href="/download/2192603.torrent"><i class="fa fa-fw fa-download"></i></a>
		<a href="magnet:?xt=urn:btih:d86318e6db71b2c015815864fa5a34c0c746269f&amp;dn=%5BASW%5D%20Choujun%21%20Choujou-senpai%20-%2009v2%20%5B1080p%20HEVC%20x265%2010Bit%5D%5BAAC%5D&amp;tr=http%3A%2F%2Fnyaa.tracker.wf%3A7777%2Fannounce"><i class="fa fa-fw fa-magnet"></i></a>
	</td>
	<td class="text-center">230.0 MiB</td>
	<td class="text-center" data-timestamp="1796159753">2026-12-01 21:15</td>
	<td class="text-center">81</td>
	<td class="text-center">26</td>
	<td class="text-center">127</td>
</tr>
<tr class="success">
	<td><a href="/?c=1_2" title="Anime - English-translated"></a></td>
	<td colspan="2">
		<a href="/view/2192591#comments" class="comments" title="3 comments"><i class="fa fa-comments-o"></i>3</a>
		<a href="/view/2192591" title="[SubsPlease] Battle Spirits Re - Zekkai no Kuu - 09v2 (1080p) [1C3C1847].mkv">[SubsPlease] Battle Spirits Re - Zekkai no Kuu - 09v2 (1080p) [1C3C1847].mkv</a>
	</td>
	<td class="text-center">
		<a href="/download/2192591.torrent"></a>
		<a href="magnet:?xt=urn:btih:0555b419347b020fde29e8f9dbda588296a431e9&amp;dn=x"></a>
	</td>
	<td class="text-center">881.2 MiB</td>
	<td class="text-center" data-timestamp="1796158000">2026-12-01 20:46</td>
	<td class="text-center">500</td>
	<td class="text-center">40</td>
	<td class="text-center">1200</td>
</tr>
<tr class="default">
	<td><a href="/?c=3_1" title="Literature - English-translated"></a></td>
	<td colspan="2"><a href="/view/42" title="Tiny">Tiny</a></td>
	<td class="text-center">
		<a href="/download/42.torrent"></a>
		<a href="magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef01&amp;dn=Tiny"></a>
	</td>
	<td class="text-center">512 Bytes</td>
	<td class="text-center" data-timestamp="1796150000">2026-12-01 18:33</td>
	<td class="text-center">0</td>
	<td class="text-center">0</td>
	<td class="text-center">0</td>
</tr>`

// samplePage wraps rows in the listing table the parser looks for.
func samplePage(rows string) string {
	return `<html><body><table class="torrent-list"><tbody>` + rows + `</tbody></table></body></html>`
}

func parseHTML(t *testing.T, html string) []Release {
	t.Helper()
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	require.NoError(t, err)
	return (&Client{Log: zerolog.Nop()}).parseReleases(doc)
}

func TestParseReleases_Sample(t *testing.T) {
	rs := parseHTML(t, samplePage(sampleRows))
	require.Len(t, rs, 3)

	r := rs[0]
	assert.Equal(t, int64(2192603), r.ID)
	assert.Equal(t, "[ASW] Choujun! Choujou-senpai - 09v2 [1080p HEVC x265 10Bit][AAC]", r.Title)
	assert.Equal(t, "Anime - English-translated", r.Category)
	assert.Equal(t, "d86318e6db71b2c015815864fa5a34c0c746269f", r.InfoHash)
	assert.True(t, strings.HasPrefix(r.Magnet, "magnet:?xt=urn:btih:"+r.InfoHash), r.Magnet)
	assert.Equal(t, int64(241172480), r.Size) // 230.0 MiB
	assert.Equal(t, int64(81), r.Seeders)
	assert.Equal(t, int64(26), r.Leechers)
	assert.Equal(t, int64(127), r.Downloads)
	assert.True(t, r.PubDate.Equal(time.Date(2026, 12, 1, 21, 15, 53, 0, time.UTC)), "pubDate %v", r.PubDate)
	assert.True(t, r.Remake)
	assert.False(t, r.Trusted)
	assert.False(t, r.Batch)

	r = rs[1]
	assert.Equal(t, int64(2192591), r.ID)
	assert.Equal(t, "[SubsPlease] Battle Spirits Re - Zekkai no Kuu - 09v2 (1080p) [1C3C1847].mkv", r.Title,
		"must be the title link, not the comments link before it")
	assert.True(t, r.Trusted)
	assert.False(t, r.Remake)

	r = rs[2]
	assert.Equal(t, int64(42), r.ID)
	assert.Equal(t, "Literature - English-translated", r.Category)
	assert.Equal(t, int64(512), r.Size)
	assert.False(t, r.Trusted || r.Remake || r.Batch)
}

// TestParseReleases_LiveIndex checks things that hold for any nyaa front
// page, against the copy scripts/dev-test.sh downloaded.
func TestParseReleases_LiveIndex(t *testing.T) {
	rs := parseHTML(t, string(testfixture.NyaaIndex(t)))
	require.Len(t, rs, 75, "nyaa shows 75 releases per page; a different count means the page changed (or isn't the listing)")

	seen := map[int64]bool{}
	for _, r := range rs {
		assert.False(t, seen[r.ID], "duplicate id %d", r.ID)
		seen[r.ID] = true

		assert.NotEmpty(t, r.Title, "id %d", r.ID)
		assert.NotEmpty(t, r.Category, "id %d", r.ID)
		assert.NotEmpty(t, r.Magnet, "id %d", r.ID)
		assert.Len(t, r.InfoHash, 40, "id %d", r.ID)
		assert.Positive(t, r.Size, "id %d", r.ID)
		assert.False(t, r.PubDate.IsZero(), "id %d has zero pubDate", r.ID)

		tags := 0
		for _, b := range []bool{r.Trusted, r.Remake, r.Batch} {
			if b {
				tags++
			}
		}
		assert.LessOrEqual(t, tags, 1, "id %d: a row has at most one of trusted/remake/batch", r.ID)
	}
}

func TestParseReleases_SkipsBrokenRows(t *testing.T) {
	rs := parseHTML(t, `<table class="torrent-list"><tbody>
		<tr><td></td><td></td><td></td></tr>
		<tr class="success">
			<td><a title="Anime - Raw"></a></td>
			<td><a title="Good">Good</a></td>
			<td><a href="/download/42.torrent"></a><a href="magnet:?xt=urn:btih:abc&dn=x"></a></td>
			<td>1.0 GiB</td><td data-timestamp="0"></td><td>1</td><td>2</td><td>3</td>
		</tr>
	</tbody></table>`)

	require.Len(t, rs, 1)
	assert.Equal(t, int64(42), rs[0].ID)
	assert.True(t, rs[0].Trusted)
	assert.Equal(t, int64(1<<30), rs[0].Size)
}

func TestParseIECSize(t *testing.T) {
	cases := map[string]int64{
		"512 Bytes":  512,
		"1.0 KiB":    1024,
		"230.0 MiB":  241172480,
		"1.5 GiB":    1610612736,
		"2.0 TiB":    2 << 40,
		"":           0,
		"garbage":    0,
		"1.0 PB":     0,
		" 3.0 GiB  ": 3 << 30,
	}
	for in, want := range cases {
		assert.Equal(t, want, parseIECSize(in), "parseIECSize(%q)", in)
	}
}

func TestParsePubDate_FallsBackToText(t *testing.T) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(`<table><tr><td>2026-12-01 21:15</td></tr></table>`))
	require.NoError(t, err)
	got := parsePubDate(doc.Find("td"))
	assert.True(t, got.Equal(time.Date(2026, 12, 1, 21, 15, 0, 0, time.UTC)), "got %v", got)
}

func TestFetchList(t *testing.T) {
	var gotPath, gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotUA = r.URL.RequestURI(), r.UserAgent()
		_, _ = w.Write([]byte(samplePage(sampleRows)))
	}))
	defer srv.Close()

	c := NewClient(zerolog.Nop(), "v1.2.3")
	c.BaseURL = srv.URL
	ok := testutil.ToFloat64(metrics.NyaaResponses.WithLabelValues("200"))
	rs, err := c.FetchList(context.Background(), 3)
	require.NoError(t, err)
	assert.Equal(t, 1.0, testutil.ToFloat64(metrics.NyaaResponses.WithLabelValues("200"))-ok)

	assert.Len(t, rs, 3)
	assert.Equal(t, "/?p=3", gotPath)
	assert.Equal(t, "goneko/v1.2.3", gotUA)
}

func TestFetchList_NonOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c := NewClient(zerolog.Nop(), "test")
	c.BaseURL = srv.URL
	limited := testutil.ToFloat64(metrics.NyaaResponses.WithLabelValues("429"))
	_, err := c.FetchList(context.Background(), 0)
	assert.ErrorContains(t, err, "429")
	assert.Equal(t, 1.0, testutil.ToFloat64(metrics.NyaaResponses.WithLabelValues("429"))-limited)
}

func TestFetchList_NoResponse(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close() // nothing listening

	c := NewClient(zerolog.Nop(), "test")
	c.BaseURL = srv.URL
	failed := testutil.ToFloat64(metrics.NyaaResponses.WithLabelValues("error"))
	_, err := c.FetchList(context.Background(), 0)
	assert.Error(t, err)
	assert.Equal(t, 1.0, testutil.ToFloat64(metrics.NyaaResponses.WithLabelValues("error"))-failed)
}

func TestReleaseKind(t *testing.T) {
	assert.Equal(t, KindTrusted, Release{Trusted: true}.Kind())
	assert.Equal(t, KindRemake, Release{Remake: true}.Kind())
	assert.Equal(t, KindBatch, Release{Batch: true}.Kind())
	assert.Equal(t, KindNormal, Release{}.Kind())
}

func TestFetchList_StopsReadingAHugeResponse(t *testing.T) {
	var written atomic.Int64
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		n, _ := w.Write([]byte(samplePage(sampleRows)))
		written.Add(int64(n))
		junk := []byte(strings.Repeat("x", 1<<20))
		for range 50 { // 50MB more
			n, err := w.Write(junk)
			written.Add(int64(n))
			if err != nil {
				return // the client hung up
			}
		}
	}))
	defer srv.Close()

	c := NewClient(zerolog.Nop(), "test")
	c.BaseURL = srv.URL
	rs, err := c.FetchList(context.Background(), 0)
	require.NoError(t, err)
	assert.Len(t, rs, 3, "parses what it read")
	<-done
	assert.Less(t, written.Load(), int64(30<<20), "stopped reading near maxPageSize, not at the end")
}
