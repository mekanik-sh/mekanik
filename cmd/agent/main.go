// Command agent is the per-node GPU health agent.
package main

import (
	"context"
	"flag"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	v1alpha1 "github.com/mekanik-sh/mekanik/api/v1alpha1"
	"github.com/mekanik-sh/mekanik/internal/agent"
)

const gpuProductLabel = "nvidia.com/gpu.product"

func main() {
	var configPath, nodeName string
	var once bool
	flag.StringVar(&configPath, "config", "/etc/mekanik/agent.yaml", "Path to the agent configuration file.")
	flag.StringVar(&nodeName, "node-name", os.Getenv("NODE_NAME"), "Name of the node this agent runs on.")
	flag.BoolVar(&once, "once", false, "Run one check cycle, publish it and exit.")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("agent")

	if nodeName == "" {
		log.Info("--node-name or NODE_NAME is required")
		os.Exit(1)
	}
	cfg, err := agent.LoadConfig(configPath)
	if err != nil {
		log.Error(err, "Loading configuration")
		os.Exit(1)
	}

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
	c, err := client.New(ctrl.GetConfigOrDie(), client.Options{Scheme: scheme})
	if err != nil {
		log.Error(err, "Creating client")
		os.Exit(1)
	}
	ctx := ctrl.SetupSignalHandler()

	gpuModel := cfg.GPUModel
	if gpuModel == "" {
		node := &corev1.Node{}
		if err := c.Get(ctx, types.NamespacedName{Name: nodeName}, node); err != nil {
			log.Error(err, "Reading node")
			os.Exit(1)
		}
		gpuModel = node.Labels[gpuProductLabel]
	}
	built, err := agent.BuildChecks(cfg, gpuModel)
	if err != nil {
		log.Error(err, "Building checks")
		os.Exit(1)
	}
	runner := &agent.Runner{Checks: built}
	reporter := &agent.Reporter{Client: c, NodeName: nodeName, Actions: cfg.Actions, Now: time.Now,
		OnReset: runner.DevicesReset}
	switch cfg.PodResourcesSocket {
	case "off":
	case "":
		reporter.PodDevices = agent.KubeletPodDevices(agent.DefaultPodResourcesSocket)
	default:
		reporter.PodDevices = agent.KubeletPodDevices(cfg.PodResourcesSocket)
	}
	log.Info("Starting", "node", nodeName, "checks", len(built), "interval", cfg.Interval.Duration, "gpuModel", gpuModel)

	cycle := func() {
		report := runner.RunOnce(ctx)
		for _, res := range report.Results {
			if !res.Healthy {
				log.Info("Unhealthy", "condition", res.Condition, "reason", res.Reason, "message", res.Message)
			}
		}
		pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if err := reporter.Publish(pctx, report); err != nil {
			log.Error(err, "Publishing results")
		}
		if err := reporter.HandleActions(pctx); err != nil {
			log.Error(err, "Handling remediation actions")
		}
	}

	cycle()
	if once {
		return
	}
	ticker := time.NewTicker(cfg.Interval.Duration)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cycle()
		}
	}
}
