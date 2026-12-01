// Package testfixture gives tests the downloaded copy of the nyaa.si front
// page. It isn't committed: scripts/dev-test.sh fetches it once (a single
// request, only when the file is missing) and reuses it after that.
package testfixture

import (
	"errors"
	"io/fs"
	"os"
	"testing"
)

// DefaultNyaaIndex is where scripts/dev-test.sh saves the page.
const DefaultNyaaIndex = "/tmp/goneko/nyaa-index.html"

// NyaaIndex returns the saved nyaa.si front page, or skips the test if it
// hasn't been downloaded. NYAA_INDEX overrides the path.
func NyaaIndex(t testing.TB) []byte {
	t.Helper()
	path := os.Getenv("NYAA_INDEX")
	if path == "" {
		path = DefaultNyaaIndex
	}
	page, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		t.Skipf("%s not found: run scripts/dev-test.sh once to download it (or set NYAA_INDEX)", path)
	}
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return page
}
