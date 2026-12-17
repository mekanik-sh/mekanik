// Package agent is the per-node health agent: it runs checks on a fixed
// cycle, writes the results as node conditions, and carries out the
// node-local remediation actions the controller requests.
package agent

import (
	"fmt"
	"os"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/mekanik-sh/mekanik/internal/agent/checks"
)

// Config is the agent's configuration file.
type Config struct {
	// Interval between check cycles; default 30s.
	Interval metav1.Duration `json:"interval,omitempty"`
	// GPUModel selects Xid family overrides. When empty the agent reads the
	// node's nvidia.com/gpu.product label.
	GPUModel string `json:"gpuModel,omitempty"`
	// PodResourcesSocket is the kubelet's pod-resources socket, used to find
	// which pods hold a faulty device. Default DefaultPodResourcesSocket;
	// "off" disables the lookup.
	PodResourcesSocket string        `json:"podResourcesSocket,omitempty"`
	Checks             []CheckConfig `json:"checks"`
	Actions            ActionsConfig `json:"actions,omitempty"`
}

// CheckConfig configures one check. Type selects which fields apply.
type CheckConfig struct {
	Name string `json:"name"`
	// Type is one of nvidia-smi, xid, network, exec, metrics, gpu-test, fake.
	Type string `json:"type"`
	// Timeout for one run; default 20s. A check that overruns is unhealthy.
	Timeout metav1.Duration `json:"timeout,omitempty"`

	// Condition is the node condition written by network and exec checks.
	Condition string `json:"condition,omitempty"`
	// Command is the nvidia-smi invocation, or the exec check's command.
	Command []string `json:"command,omitempty"`

	// nvidia-smi
	ExpectedCount   int `json:"expectedCount,omitempty"`
	MaxTemperatureC int `json:"maxTemperatureC,omitempty"`
	// StatePath overrides where the nvidia-smi check keeps its GPU count and
	// the xid check its latched codes.
	StatePath string `json:"statePath,omitempty"`

	// xid; Path is also the fake check's file.
	Path       string             `json:"path,omitempty"`
	Fatal      []int              `json:"fatal,omitempty"`
	Ignore     []int              `json:"ignore,omitempty"`
	ClearAfter metav1.Duration    `json:"clearAfter,omitempty"`
	Families   []checks.XidFamily `json:"families,omitempty"`

	// network
	SysfsRoot          string `json:"sysfsRoot,omitempty"`
	InterfaceGlob      string `json:"interfaceGlob,omitempty"`
	ExpectedInterfaces int    `json:"expectedInterfaces,omitempty"`
	ExpectedRDMAPorts  int    `json:"expectedRDMAPorts,omitempty"`

	// metrics
	URL   string              `json:"url,omitempty"`
	Rules []checks.MetricRule `json:"rules,omitempty"`

	// gpu-test: how often the test runs; default 1h. In Command, "{self}" is
	// replaced by the agent container's root as the host sees it, so the test
	// program in the agent image can be run in the host's namespaces.
	Every metav1.Duration `json:"every,omitempty"`

	// fake
	Conditions []string `json:"conditions,omitempty"`
	Devices    []string `json:"devices,omitempty"`
}

// ActionsConfig holds the commands for node-local remediation actions. An
// action with no command is disabled: the agent reports it as failed.
type ActionsConfig struct {
	// ResetGPU is the reset command. An argument "{devices}" is replaced by
	// the comma-separated UUIDs to reset: the devices the checks blame, or
	// every device when none is blamed. Without it the command is taken to
	// reset every device.
	ResetGPU []string        `json:"resetGPU,omitempty"`
	Reboot   []string        `json:"reboot,omitempty"`
	Timeout  metav1.Duration `json:"timeout,omitempty"`
}

// LoadConfig reads and validates the configuration file.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := &Config{}
	if err := yaml.UnmarshalStrict(data, cfg); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	if cfg.Interval.Duration == 0 {
		cfg.Interval.Duration = 30 * time.Second
	}
	if cfg.Actions.Timeout.Duration == 0 {
		cfg.Actions.Timeout.Duration = 2 * time.Minute
	}
	if len(cfg.Checks) == 0 {
		return nil, fmt.Errorf("%s configures no checks", path)
	}
	return cfg, nil
}

// StateDir is where checks keep what must survive an agent restart. The
// DaemonSet mounts it from the host.
const StateDir = "/var/lib/mekanik"

func orDefault(s, def string) string {
	if s != "" {
		return s
	}
	return def
}

// TimedCheck pairs a check with its timeout.
type TimedCheck struct {
	checks.Check
	Timeout time.Duration
}

// BuildChecks turns the configuration into runnable checks. Any check that
// cannot be built is an error: a check must never silently not run.
func BuildChecks(cfg *Config, gpuModel string) ([]TimedCheck, error) {
	var out []TimedCheck
	names := map[string]bool{}
	for i, c := range cfg.Checks {
		if c.Name == "" {
			c.Name = fmt.Sprintf("%s-%d", c.Type, i)
		}
		if names[c.Name] {
			return nil, fmt.Errorf("duplicate check name %q", c.Name)
		}
		names[c.Name] = true

		var check checks.Check
		switch c.Type {
		case "nvidia-smi":
			cmd := c.Command
			if len(cmd) == 0 {
				cmd = []string{"nvidia-smi"}
			}
			check = &checks.NvidiaSmi{CheckName: c.Name, Command: cmd, ExpectedCount: c.ExpectedCount, MaxTemperatureC: c.MaxTemperatureC,
				CountPath: orDefault(c.StatePath, StateDir+"/gpu-count-"+c.Name)}
		case "xid":
			x := checks.NewXid(c.Name, c.Path, c.ClearAfter.Duration, c.Fatal, c.Ignore, c.Families, gpuModel)
			x.BootTime = checks.BootTime()
			x.StatePath = orDefault(c.StatePath, StateDir+"/xid-state-"+c.Name+".json")
			check = x
		case "network":
			n, err := checks.NewNetwork(c.Name, c.Condition, c.SysfsRoot, c.InterfaceGlob, c.ExpectedInterfaces, c.ExpectedRDMAPorts)
			if err != nil {
				return nil, fmt.Errorf("check %q: %w", c.Name, err)
			}
			check = n
		case "exec":
			if c.Condition == "" || len(c.Command) == 0 {
				return nil, fmt.Errorf("check %q: exec needs condition and command", c.Name)
			}
			check = &checks.Exec{CheckName: c.Name, Condition: c.Condition, Command: c.Command}
		case "metrics":
			if c.URL == "" || len(c.Rules) == 0 {
				return nil, fmt.Errorf("check %q: metrics needs url and rules", c.Name)
			}
			for _, r := range c.Rules {
				if r.Metric == "" || r.Condition == "" {
					return nil, fmt.Errorf("check %q: every rule needs metric and condition", c.Name)
				}
			}
			check = &checks.Metrics{CheckName: c.Name, URL: c.URL, Rules: c.Rules}
		case "gpu-test":
			cmd := c.Command
			if len(cmd) == 0 {
				cmd = []string{"nsenter", "-t", "1", "-m", "--", "{self}/gputest"}
			}
			self := fmt.Sprintf("/proc/%d/root", os.Getpid())
			resolved := make([]string, len(cmd))
			for i, arg := range cmd {
				resolved[i] = strings.ReplaceAll(arg, "{self}", self)
			}
			every := c.Every.Duration
			if every == 0 {
				every = time.Hour
			}
			check = &checks.GPUTest{CheckName: c.Name, Condition: orDefault(c.Condition, checks.ConditionGPUComputeError),
				Command: resolved, Every: every}
		case "fake":
			if c.Path == "" || len(c.Conditions) == 0 {
				return nil, fmt.Errorf("check %q: fake needs path and conditions", c.Name)
			}
			check = &checks.Fake{CheckName: c.Name, Path: c.Path, Owned: c.Conditions, DeviceList: c.Devices}
		default:
			return nil, fmt.Errorf("check %q: unknown type %q", c.Name, c.Type)
		}
		timeout := c.Timeout.Duration
		if timeout == 0 {
			timeout = 20 * time.Second
			if c.Type == "gpu-test" {
				timeout = 2 * time.Minute
			}
		}
		out = append(out, TimedCheck{Check: check, Timeout: timeout})
	}
	return out, nil
}
