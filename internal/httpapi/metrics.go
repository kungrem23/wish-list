package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/felixge/httpsnoop"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type apiMetrics struct {
	registry         *prometheus.Registry
	requests         *prometheus.CounterVec
	duration         *prometheus.HistogramVec
	slotRejections   prometheus.Counter
	photoWriteErrors prometheus.Counter
}

func newAPIMetrics(db *pgxpool.Pool, slots chan struct{}) *apiMetrics {
	registry := prometheus.NewRegistry()
	factory := promauto.With(registry)
	m := &apiMetrics{
		registry: registry,
		requests: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "http_server_requests_total", Help: "Completed API requests by HTTP status.",
		}, []string{"method", "route", "status_code"}),
		duration: factory.NewHistogramVec(prometheus.HistogramOpts{
			Name: "http_server_request_duration_seconds", Help: "API request handling time in seconds.",
			Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 20, 30},
		}, []string{"method", "route"}),
		slotRejections: factory.NewCounter(prometheus.CounterOpts{
			Name: "wishlist_photo_upload_slot_rejections_total", Help: "Upload requests rejected because every slot was in use.",
		}),
		photoWriteErrors: factory.NewCounter(prometheus.CounterOpts{
			Name: "wishlist_photo_upload_write_errors_total", Help: "Failed S3 object writes by the API.",
		}),
	}
	factory.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "wishlist_photo_upload_slots_used",
		Help: "Upload slots currently in use.",
	}, func() float64 { return float64(len(slots)) })
	factory.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "wishlist_photo_upload_slots_capacity",
		Help: "Maximum simultaneous upload requests.",
	}, func() float64 { return float64(cap(slots)) })
	if db != nil {
		factory.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "wishlist_db_pool_acquired_connections",
			Help: "Pool connections currently checked out.",
		}, func() float64 { return float64(db.Stat().AcquiredConns()) })
		factory.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "wishlist_db_pool_max_connections",
			Help: "Maximum connections in the pool.",
		}, func() float64 { return float64(db.Stat().MaxConns()) })
		factory.NewCounterFunc(prometheus.CounterOpts{
			Name: "wishlist_db_pool_waits_total",
			Help: "Successful acquires that waited for an empty pool.",
		}, func() float64 { return float64(db.Stat().EmptyAcquireCount()) })
		factory.NewCounterFunc(prometheus.CounterOpts{
			Name: "wishlist_db_pool_wait_seconds_total",
			Help: "Seconds spent waiting for successful acquires from an empty pool.",
		}, func() float64 { return db.Stat().EmptyAcquireWaitTime().Seconds() })
		factory.NewCounterFunc(prometheus.CounterOpts{
			Name: "wishlist_db_pool_canceled_acquires_total",
			Help: "Acquires canceled by context, including deadline expiry.",
		}, func() float64 { return float64(db.Stat().CanceledAcquireCount()) })
	}
	return m
}

func (m *apiMetrics) handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

func (m *apiMetrics) observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		result := httpsnoop.CaptureMetrics(next, w, r)
		_, route, ok := strings.Cut(r.Pattern, " ")
		if !ok {
			route = "unmatched"
		}
		method := r.Method
		switch method {
		case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "CONNECT", "TRACE":
		default:
			method = "OTHER"
		}
		m.requests.WithLabelValues(method, route, strconv.Itoa(result.Code)).Inc()
		m.duration.WithLabelValues(method, route).Observe(result.Duration.Seconds())
	})
}
