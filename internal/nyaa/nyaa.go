// Package nyaa scrapes the nyaa.si front page listing.
package nyaa

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/rs/zerolog"

	"goneko/internal/metrics"
)

const BaseURL = "https://nyaa.si"

// maxPageSize caps how much of a response is read.
const maxPageSize = 10 << 20

// Release is a single torrent row from the nyaa listing.
type Release struct {
	ID        int64     `bson:"id" json:"id"`
	Title     string    `bson:"title" json:"title"`
	Category  string    `bson:"category" json:"category"`
	InfoHash  string    `bson:"infoHash" json:"infoHash"`
	Magnet    string    `bson:"magnet" json:"magnet"`
	Downloads int64     `bson:"downloads" json:"downloads"`
	Leechers  int64     `bson:"leechers" json:"leechers"`
	Seeders   int64     `bson:"seeders" json:"seeders"`
	Size      int64     `bson:"size" json:"size"`
	PubDate   time.Time `bson:"pubDate" json:"pubDate"`
	Remake    bool      `bson:"remake" json:"remake"`
	Trusted   bool      `bson:"trusted" json:"trusted"`
	Batch     bool      `bson:"batch" json:"batch"`
	// Set by the store (first seen / last updated), not by the scraper.
	CreatedAt time.Time `bson:"createdAt" json:"createdAt"`
	UpdatedAt time.Time `bson:"updatedAt" json:"updatedAt"`
}

// Release kinds: what the row's colour on nyaa means.
const (
	KindTrusted = "trusted"
	KindRemake  = "remake"
	KindBatch   = "batch"
	KindNormal  = "normal"
)

// Kind is the release's kind. A nyaa row only ever has one (it's the row's
// colour), so this just picks it.
func (r Release) Kind() string {
	switch {
	case r.Trusted:
		return KindTrusted
	case r.Remake:
		return KindRemake
	case r.Batch:
		return KindBatch
	}
	return KindNormal
}

type Client struct {
	HTTP      *http.Client
	Log       zerolog.Logger
	BaseURL   string // site to scrape; overridden in tests
	UserAgent string
}

// NewClient returns a client that identifies itself as goneko/<version>.
func NewClient(log zerolog.Logger, version string) *Client {
	return &Client{
		HTTP:      &http.Client{Timeout: 30 * time.Second},
		Log:       log,
		BaseURL:   BaseURL,
		UserAgent: "goneko/" + version,
	}
}

// FetchList fetches and parses one page of the nyaa listing.
// Callers are responsible for rate limiting (see the scraper loop in main).
func (c *Client) FetchList(ctx context.Context, page int) ([]Release, error) {
	url := fmt.Sprintf("%s/?p=%d", c.BaseURL, page)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.UserAgent)

	res, err := c.HTTP.Do(req)
	if err != nil {
		if ctx.Err() == nil { // not just shutting down
			metrics.NyaaResponses.WithLabelValues("error").Inc()
		}
		return nil, err
	}
	defer res.Body.Close()
	metrics.NyaaResponses.WithLabelValues(strconv.Itoa(res.StatusCode)).Inc()

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: status %d", url, res.StatusCode)
	}

	// The page is ~120KB; anything near this cap isn't nyaa's listing.
	doc, err := goquery.NewDocumentFromReader(io.LimitReader(res.Body, maxPageSize))
	if err != nil {
		return nil, fmt.Errorf("parse html: %w", err)
	}
	return c.parseReleases(doc), nil
}

var (
	downloadRe = regexp.MustCompile(`^/download/(\d+)\.torrent$`)
	btihRe     = regexp.MustCompile(`btih:([^&]+)`)
	sizeRe     = regexp.MustCompile(`([\d.]+) (Bytes|[KMGTP]iB)`)
	unitMap    = map[string]float64{
		"Bytes": 1,
		"KiB":   1 << 10,
		"MiB":   1 << 20,
		"GiB":   1 << 30,
		"TiB":   1 << 40,
		"PiB":   1 << 50,
	}
)

func (c *Client) parseReleases(doc *goquery.Document) []Release {
	var out []Release
	doc.Find(".torrent-list tbody tr").Each(func(i int, row *goquery.Selection) {
		tds := row.Find("td")
		links := tds.Eq(2).Find("a")

		dlHref, _ := links.Eq(0).Attr("href")
		magnet, _ := links.Eq(1).Attr("href")
		category, _ := tds.Eq(0).Find("a").Attr("title")
		title, _ := tds.Eq(1).Find("a").Last().Attr("title")

		var id int64
		if m := downloadRe.FindStringSubmatch(dlHref); m != nil {
			id, _ = strconv.ParseInt(m[1], 10, 64)
		}
		var infoHash string
		if m := btihRe.FindStringSubmatch(magnet); m != nil {
			infoHash = m[1]
		}

		if id == 0 || title == "" || category == "" || magnet == "" || infoHash == "" {
			c.Log.Warn().Int("row", i).Int64("id", id).Str("title", title).Msg("skipping unparseable row")
			return
		}

		out = append(out, Release{
			ID:        id,
			Title:     title,
			Category:  category,
			InfoHash:  infoHash,
			Magnet:    magnet,
			Size:      parseIECSize(tds.Eq(3).Text()),
			PubDate:   parsePubDate(tds.Eq(4)),
			Seeders:   parseInt(tds.Eq(5).Text()),
			Leechers:  parseInt(tds.Eq(6).Text()),
			Downloads: parseInt(tds.Eq(7).Text()),
			Trusted:   row.HasClass("success"),
			Remake:    row.HasClass("danger"),
			Batch:     row.HasClass("warning"),
		})
	})
	return out
}

func parseInt(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}

func parseIECSize(s string) int64 {
	m := sizeRe.FindStringSubmatch(s)
	if m == nil {
		return 0
	}
	f, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0
	}
	return int64(f*unitMap[m[2]] + 0.5)
}

// parsePubDate prefers the unix data-timestamp attribute and falls back to
// the displayed text (which nyaa renders in UTC).
func parsePubDate(td *goquery.Selection) time.Time {
	if ts, ok := td.Attr("data-timestamp"); ok {
		if n, err := strconv.ParseInt(ts, 10, 64); err == nil {
			return time.Unix(n, 0).UTC()
		}
	}
	t, _ := time.Parse("2006-01-02 15:04", strings.TrimSpace(td.Text()))
	return t
}
