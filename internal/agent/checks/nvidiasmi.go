package checks

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
)

const nvidiaSmiQuery = "index,uuid,pci.bus_id,name,temperature.gpu," +
	"ecc.errors.uncorrected.volatile.total,retired_pages.pending"

// NvidiaSmi checks GPU presence, uncorrectable memory errors and temperature
// by querying nvidia-smi.
type NvidiaSmi struct {
	CheckName string
	// Command is how to invoke nvidia-smi, for example {"nsenter","-t","1","-m","--","nvidia-smi"}.
	Command []string
	// ExpectedCount is how many GPUs the node should have; 0 means at least one.
	ExpectedCount int
	// MaxTemperatureC is the temperature at or above which a GPU is unhealthy; 0 disables it.
	MaxTemperatureC int

	mu      sync.Mutex
	devices []string
	byPCI   map[string]string
}

func (n *NvidiaSmi) Name() string { return n.CheckName }

func (n *NvidiaSmi) Conditions() []string {
	return []string{ConditionGPUMissing, ConditionGPUMemoryError, ConditionGPUThermal}
}

func (n *NvidiaSmi) Devices() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.devices...)
}

func (n *NvidiaSmi) UUIDForPCI(address string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.byPCI[NormalizePCI(address)]
}

func (n *NvidiaSmi) Run(ctx context.Context) ([]Result, error) {
	argv := append(append([]string{}, n.Command...), "--query-gpu="+nvidiaSmiQuery, "--format=csv,noheader,nounits")
	out, err := runCommand(ctx, argv)
	if err != nil {
		return nil, fmt.Errorf("nvidia-smi: %w: %s", err, firstLine(out))
	}
	return n.evaluate(out)
}

func (n *NvidiaSmi) evaluate(out string) ([]Result, error) {
	missing := healthy(ConditionGPUMissing, "")
	memory := healthy(ConditionGPUMemoryError, "")
	thermal := healthy(ConditionGPUThermal, "")
	var devices []string
	byPCI := map[string]string{}

	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Split(line, ",")
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		if len(f) != 7 {
			return nil, fmt.Errorf("nvidia-smi: unexpected output line %q", firstLine(line))
		}
		uuid, pci := f[1], f[2]
		if !strings.HasPrefix(uuid, "GPU-") {
			// The driver sees a device it cannot identify, e.g. "[Unknown Error]".
			missing = Result{Condition: ConditionGPUMissing, Reason: "GPUUnreadable",
				Message: fmt.Sprintf("GPU %s at %s reports %s", f[0], pci, uuid)}
			continue
		}
		devices = append(devices, uuid)
		byPCI[NormalizePCI(pci)] = uuid

		if temp, ok := number(f[4]); ok && n.MaxTemperatureC > 0 && temp >= float64(n.MaxTemperatureC) {
			thermal.Healthy, thermal.Reason = false, "GPUTooHot"
			thermal.Message = fmt.Sprintf("GPU %s is at %.0fC (limit %dC)", uuid, temp, n.MaxTemperatureC)
			thermal.FaultyDevices = append(thermal.FaultyDevices, uuid)
		}
		ecc, eccOK := number(f[5])
		pending := strings.EqualFold(f[6], "yes")
		if (eccOK && ecc > 0) || pending {
			memory.Healthy, memory.Reason = false, "UncorrectableMemoryError"
			memory.Message = fmt.Sprintf("GPU %s: %s uncorrectable ECC errors, page retirement pending=%s", uuid, f[5], f[6])
			memory.FaultyDevices = append(memory.FaultyDevices, uuid)
		}
		if unreadable(f[4]) || unreadable(f[5]) {
			missing = Result{Condition: ConditionGPUMissing, Reason: "GPUUnreadable",
				Message: fmt.Sprintf("GPU %s returns errors for its sensors", uuid), FaultyDevices: []string{uuid}}
		}
	}

	want := n.ExpectedCount
	if want == 0 {
		want = 1
	}
	if missing.Healthy && len(devices) < want {
		missing = Result{Condition: ConditionGPUMissing, Reason: "GPUCountLow",
			Message: fmt.Sprintf("found %d GPU(s), expected %d", len(devices), want)}
	}
	if missing.Healthy {
		missing.Message = fmt.Sprintf("%d GPU(s) present", len(devices))
	}

	n.mu.Lock()
	n.devices, n.byPCI = devices, byPCI
	n.mu.Unlock()
	return []Result{missing, memory, thermal}, nil
}

func number(s string) (float64, bool) {
	v, err := strconv.ParseFloat(s, 64)
	return v, err == nil
}

// unreadable reports whether a field carries a driver error rather than a
// value or a plain "not supported".
func unreadable(s string) bool {
	l := strings.ToLower(s)
	return strings.Contains(l, "error") || strings.Contains(l, "err!") || strings.Contains(l, "requires reset")
}
