package controller

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	v1alpha1 "github.com/mekanik-sh/mekanik/api/v1alpha1"
	"github.com/mekanik-sh/mekanik/internal/health"
)

var (
	actionsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mekanik_remediation_actions_total",
		Help: "Remediation actions that finished, by action and result.",
	}, []string{"action", "result"})
	remediationsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mekanik_remediations_total",
		Help: "Node remediations that finished, by policy and final phase.",
	}, []string{"policy", "phase"})
	remediationSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mekanik_remediation_duration_seconds",
		Help:    "Time from the start of a remediation to its final phase.",
		Buckets: prometheus.ExponentialBuckets(15, 2, 10),
	}, []string{"phase"})
	nodesDesc = prometheus.NewDesc("mekanik_nodes",
		"Governed nodes by policy and state. healthy / sum is the schedulable share.",
		[]string{"policy", "state"}, nil)
)

func init() {
	metrics.Registry.MustRegister(actionsTotal, remediationsTotal, remediationSeconds)
}

var nodeStates = []string{
	health.StateHealthy, health.StateProblem, health.StateRemediating, health.StateFailed, health.StateUnvalidated,
}

// policyStates counts governed nodes per state for every policy.
func policyStates(ctx context.Context, c client.Reader, now time.Time) (map[string]map[string]int32, error) {
	policies := &v1alpha1.RemediationPolicyList{}
	if err := c.List(ctx, policies); err != nil {
		return nil, err
	}
	nodes := &corev1.NodeList{}
	if err := c.List(ctx, nodes); err != nil {
		return nil, err
	}
	rems := &v1alpha1.NodeRemediationList{}
	if err := c.List(ctx, rems); err != nil {
		return nil, err
	}
	remediating := map[string]bool{}
	for i := range rems.Items {
		if !rems.Items[i].Status.Phase.Terminal() {
			remediating[rems.Items[i].Spec.NodeName] = true
		}
	}
	counts := map[string]map[string]int32{}
	for i := range policies.Items {
		counts[policies.Items[i].Name] = map[string]int32{}
	}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if policy := health.PolicyFor(policies.Items, node); policy != nil {
			counts[policy.Name][health.Classify(node, policy, remediating[node.Name], now)]++
		}
	}
	return counts, nil
}

// NodeStateCollector reports mekanik_nodes from the manager's cache at scrape time.
type NodeStateCollector struct {
	Client client.Reader
	Clock  clock.PassiveClock
}

// Describe implements prometheus.Collector.
func (c *NodeStateCollector) Describe(ch chan<- *prometheus.Desc) { ch <- nodesDesc }

// Collect implements prometheus.Collector.
func (c *NodeStateCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	counts, err := policyStates(ctx, c.Client, c.Clock.Now())
	if err != nil {
		return
	}
	for policy, states := range counts {
		for _, state := range nodeStates {
			ch <- prometheus.MustNewConstMetric(nodesDesc, prometheus.GaugeValue, float64(states[state]), policy, state)
		}
	}
}
