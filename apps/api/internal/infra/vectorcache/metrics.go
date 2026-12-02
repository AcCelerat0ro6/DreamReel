package vectorcache

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	lookups           = promauto.NewCounterVec(prometheus.CounterOpts{Name: "dreamreel_vector_cache_lookups_total", Help: "Per-ID vector cache lookups, including L2 double checks."}, []string{"level", "result"})
	dbIDs             = promauto.NewHistogram(prometheus.HistogramOpts{Name: "dreamreel_vector_db_batch_size", Help: "IDs in each vector DB query.", Buckets: []float64{1, 4, 16, 64, 128, 200}})
	rejectedFills     = promauto.NewCounter(prometheus.CounterOpts{Name: "dreamreel_vector_rejected_fills_total", Help: "Fills rejected after lease revocation or expiry."})
	leaseAttempts     = promauto.NewCounter(prometheus.CounterOpts{Name: "dreamreel_vector_lease_attempts_total", Help: "Application-side lease obtain attempts, including retries."})
	leaseWait         = promauto.NewHistogram(prometheus.HistogramOpts{Name: "dreamreel_vector_lease_wait_seconds", Help: "Time spent waiting after an unsuccessful lease round.", Buckets: []float64{.005, .01, .025, .05, .1, .25, 1, 2}})
	subscriptionReady = promauto.NewGauge(prometheus.GaugeOpts{Name: "dreamreel_vector_subscription_ready", Help: "Local cache invalidation subscription is active."})
	oldestPending     = promauto.NewGauge(prometheus.GaugeOpts{Name: "dreamreel_vector_oldest_outbox_seconds", Help: "Age of oldest unacknowledged invalidation."})
)
