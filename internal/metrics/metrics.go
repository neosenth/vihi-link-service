package metrics

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"time"
)

type Metrics struct {
	requestsTotal      atomic.Uint64
	requestErrors      atomic.Uint64
	previewCacheHit    atomic.Uint64
	previewCacheMiss   atomic.Uint64
	previewCacheStale  atomic.Uint64
	feedFallbackServed atomic.Uint64
	lastUpdatedUnix    atomic.Int64
}

func New() *Metrics {
	m := &Metrics{}
	m.lastUpdatedUnix.Store(time.Now().Unix())
	return m
}

func (m *Metrics) IncRequests() {
	m.requestsTotal.Add(1)
	m.lastUpdatedUnix.Store(time.Now().Unix())
}

func (m *Metrics) IncErrors() {
	m.requestErrors.Add(1)
	m.lastUpdatedUnix.Store(time.Now().Unix())
}

func (m *Metrics) IncCacheHit()           { m.previewCacheHit.Add(1) }
func (m *Metrics) IncCacheMiss()          { m.previewCacheMiss.Add(1) }
func (m *Metrics) IncCacheStale()         { m.previewCacheStale.Add(1) }
func (m *Metrics) IncFeedFallbackServed() { m.feedFallbackServed.Add(1) }

func (m *Metrics) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	_, _ = fmt.Fprintf(w,
		"share_link_requests_total %d\nshare_link_request_errors_total %d\nshare_link_preview_cache_hits_total %d\nshare_link_preview_cache_misses_total %d\nshare_link_preview_cache_stale_total %d\nshare_link_preview_stale_fallback_total %d\nshare_link_metrics_last_updated_unix %d\n",
		m.requestsTotal.Load(),
		m.requestErrors.Load(),
		m.previewCacheHit.Load(),
		m.previewCacheMiss.Load(),
		m.previewCacheStale.Load(),
		m.feedFallbackServed.Load(),
		m.lastUpdatedUnix.Load(),
	)
}
