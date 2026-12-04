package metrics

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMetricsFollowPrometheusConventions(t *testing.T) {
	SetBuildInfo("v1.2.3")
	RegisterIRC(func() bool { return true }, func() int { return 4 })

	problems, err := testutil.GatherAndLint(prometheus.DefaultGatherer)
	require.NoError(t, err)
	for _, p := range problems {
		if strings.HasPrefix(p.Metric, ns+"_") {
			t.Errorf("%s: %s", p.Metric, p.Text)
		}
	}
}

func TestSeriesExistFromTheStart(t *testing.T) {
	// So rate()/increase() work from the first scrape after a restart.
	assert.Equal(t, 3, testutil.CollectAndCount(Scrapes))
	assert.Equal(t, 3, testutil.CollectAndCount(IRCDropped))
	assert.Equal(t, 2, testutil.CollectAndCount(IRCNickRecoveries))
	assert.Equal(t, 4, testutil.CollectAndCount(MongoErrors))
}
