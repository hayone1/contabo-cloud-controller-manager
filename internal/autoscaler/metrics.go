package autoscaler

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	ordersTotal    = counterVec("contabo_autoscaler_orders_total", "Servers that the provider bought.")
	reusedTotal    = counterVec("contabo_autoscaler_reused_total", "Free servers that the provider claimed.")
	releasedTotal  = counterVec("contabo_autoscaler_released_total", "Servers that the provider gave back to the pool.")
	cancelledTotal = prometheus.NewCounter(prometheus.CounterOpts{Name: "contabo_autoscaler_cancelled_total", Help: "Servers that the provider cancelled."})
	revokedTotal   = prometheus.NewCounter(prometheus.CounterOpts{Name: "contabo_autoscaler_revoked_total", Help: "Cancellations that the provider revoked."})
)

func counterVec(name, help string) *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{Name: name, Help: help}, []string{"node_group"})
}

func init() {
	metrics.Registry.MustRegister(ordersTotal, reusedTotal, releasedTotal, cancelledTotal, revokedTotal)
}
