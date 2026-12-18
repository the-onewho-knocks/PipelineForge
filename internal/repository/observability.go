package repository

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	retriesScheduled = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pipelineforge_repository_retries_total",
		Help: "Repository retries successfully scheduled.",
	}, []string{"mode", "stage"})
	timeToReady = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "pipelineforge_repository_time_to_ready_seconds",
		Help:    "Time from submission to a searchable snapshot, including queue time.",
		Buckets: []float64{1, 3, 5, 10, 20, 30, 60, 120, 300, 900, 3600},
	}, []string{"mode"})
)

type queueCollector struct {
	store Store
	depth *prometheus.Desc
	up    *prometheus.Desc
}

func (s Store) QueueCollector() prometheus.Collector {
	return queueCollector{
		store: s,
		depth: prometheus.NewDesc("pipelineforge_repository_active_runs",
			"Queued and running jobs in the PostgreSQL run ledger.", []string{"mode", "status"}, nil),
		up: prometheus.NewDesc("pipelineforge_repository_queue_metrics_up",
			"Whether the run ledger was reachable during the metrics scrape.", nil, nil),
	}
}

func (c queueCollector) Describe(out chan<- *prometheus.Desc) {
	out <- c.depth
	out <- c.up
}

func (c queueCollector) Collect(out chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	rows, err := c.store.DB.Query(ctx, `SELECT mode, status, count(*) FROM repository_runs
		WHERE status IN ('queued', 'running') GROUP BY mode, status`)
	if err != nil {
		out <- prometheus.MustNewConstMetric(c.up, prometheus.GaugeValue, 0)
		return
	}
	defer rows.Close()
	counts := make(map[[2]string]int64)
	for rows.Next() {
		var mode, status string
		var count int64
		if rows.Scan(&mode, &status, &count) != nil {
			out <- prometheus.MustNewConstMetric(c.up, prometheus.GaugeValue, 0)
			return
		}
		counts[[2]string{mode, status}] = count
	}
	if rows.Err() != nil {
		out <- prometheus.MustNewConstMetric(c.up, prometheus.GaugeValue, 0)
		return
	}
	out <- prometheus.MustNewConstMetric(c.up, prometheus.GaugeValue, 1)
	for _, mode := range []string{"code", "activity"} {
		for _, status := range []string{"queued", "running"} {
			out <- prometheus.MustNewConstMetric(c.depth, prometheus.GaugeValue, float64(counts[[2]string{mode, status}]), mode, status)
		}
	}
}
