package checks

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const nvidiaSmiQuery = "index,uuid,pci.bus_id,name,temperature.gpu," +
	"ecc.errors.uncorrected.volatile.total,retired_pages.pending"

// Page retirement (retired_pages.*) only exists up to the V100 generation.
// A100, H100 and later repair memory by row remapping, reported by this query.
const nvidiaSmiRemapQuery = "gpu_uuid,remapped_rows.pending,remapped_rows.failure"

// Signs of a GPU that works but slowly: a PCIe link with fewer lanes than the
// card supports, and the driver slowing the clocks for a hardware reason.
// Link speed is left out on purpose: an idle GPU drops it to save power.
// Drivers before 550 know the slowdown fields as clocks_throttle_reasons.
var nvidiaSmiDegradedQueries = []string{
	"uuid,pcie.link.width.current,pcie.link.width.max,clocks_event_reasons.hw_slowdown," +
		"clocks_event_reasons.hw_thermal_slowdown,clocks_event_reasons.hw_power_brake_slowdown",
	"uuid,pcie.link.width.current,pcie.link.width.max,clocks_throttle_reasons.hw_slowdown," +
		"clocks_throttle_reasons.hw_thermal_slowdown,clocks_throttle_reasons.hw_power_brake_slowdown",
}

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
	// CountPath remembers the most GPUs this node has ever shown. With no
	// ExpectedCount, fewer than that is a missing GPU. Empty disables it.
	CountPath string

	mu      sync.Mutex
	devices []string
	byPCI   map[string]string
}

func (n *NvidiaSmi) Name() string { return n.CheckName }

func (n *NvidiaSmi) Conditions() []string {
	return []string{ConditionGPUMissing, ConditionGPUMemoryError, ConditionGPUThermal, ConditionGPUDegraded}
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
	// GPUs without row remapping make this query fail or print nothing, which
	// is not a fault. A hang still is: that fails the whole check.
	remapArgv := append(append([]string{}, n.Command...), "--query-remapped-rows="+nvidiaSmiRemapQuery, "--format=csv,noheader,nounits")
	remapped, err := runCommand(ctx, remapArgv)
	if ctx.Err() != nil {
		return nil, fmt.Errorf("nvidia-smi --query-remapped-rows: %w", ctx.Err())
	}
	if err != nil {
		remapped = ""
	}
	// The same holds for the slow-GPU fields on drivers that lack them.
	degraded := ""
	for _, query := range nvidiaSmiDegradedQueries {
		argv := append(append([]string{}, n.Command...), "--query-gpu="+query, "--format=csv,noheader,nounits")
		degraded, err = runCommand(ctx, argv)
		if ctx.Err() != nil {
			return nil, fmt.Errorf("nvidia-smi --query-gpu=%s: %w", firstLine(query), ctx.Err())
		}
		if err == nil {
			break
		}
		degraded = ""
	}
	return n.evaluate(out, remapped, degraded)
}

// degradedGPUs reads the slow-GPU query. It returns why each affected GPU is
// slow, and whether the driver reported link width and slowdown at all.
func degradedGPUs(out string) (bad map[string]string, linkSeen, slowdownSeen bool) {
	bad = map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Split(line, ",")
		if len(f) != 6 {
			continue
		}
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		uuid := f[0]
		if !strings.HasPrefix(uuid, "GPU-") {
			continue
		}
		var why []string
		current, okCurrent := number(f[1])
		maximum, okMax := number(f[2])
		if okCurrent && okMax {
			linkSeen = true
			if current < maximum {
				why = append(why, fmt.Sprintf("PCIe link is x%.0f, the card supports x%.0f", current, maximum))
			}
		}
		for i, name := range []string{"hardware slowdown", "hardware thermal slowdown", "power brake slowdown"} {
			switch strings.ToLower(f[3+i]) {
			case "active":
				slowdownSeen = true
				why = append(why, name+" is active")
			case "not active":
				slowdownSeen = true
			}
		}
		if len(why) > 0 {
			bad[uuid] = strings.Join(why, "; ")
		}
	}
	return bad, linkSeen, slowdownSeen
}

// remappedRows parses the row remapping query into UUID -> "pending" or
// "failure". Lines it cannot read are skipped.
func remappedRows(out string) map[string]string {
	bad := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Split(line, ",")
		if len(f) != 3 {
			continue
		}
		uuid := strings.TrimSpace(f[0])
		if !strings.HasPrefix(uuid, "GPU-") {
			continue
		}
		switch {
		case isYes(f[2]):
			bad[uuid] = "failure"
		case isYes(f[1]):
			bad[uuid] = "pending"
		}
	}
	return bad
}

func isYes(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	return s == "yes" || s == "1"
}

func (n *NvidiaSmi) evaluate(out, remapped, degradedOut string) ([]Result, error) {
	remap := remappedRows(remapped)
	missing := healthy(ConditionGPUMissing, "")
	memory := healthy(ConditionGPUMemoryError, "")
	thermal := healthy(ConditionGPUThermal, "")
	var devices []string
	byPCI := map[string]string{}

	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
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
		} else if state := remap[uuid]; state != "" {
			memory.Healthy, memory.Reason = false, "RowRemapFailure"
			if state == "pending" {
				memory.Reason = "RowRemapPending"
			}
			memory.Message = strings.TrimSpace(memory.Message + fmt.Sprintf(" GPU %s: row remapping %s", uuid, state))
			memory.FaultyDevices = append(memory.FaultyDevices, uuid)
		}
		if unreadable(f[4]) || unreadable(f[5]) {
			missing = Result{Condition: ConditionGPUMissing, Reason: "GPUUnreadable",
				Message: fmt.Sprintf("GPU %s returns errors for its sensors", uuid), FaultyDevices: []string{uuid}}
		}
	}

	want, source := n.ExpectedCount, "expected"
	if want == 0 {
		want = 1
		if seen := n.seenCount(len(devices)); seen > want {
			want, source = seen, "this node had"
		}
	}
	if missing.Healthy && len(devices) < want {
		missing = Result{Condition: ConditionGPUMissing, Reason: "GPUCountLow",
			Message: fmt.Sprintf("found %d GPU(s), %s %d", len(devices), source, want)}
	}
	if missing.Healthy {
		missing.Message = fmt.Sprintf("%d GPU(s) present", len(devices))
	}

	if memory.Healthy {
		memory.Message = memoryCoverage(out, remapped)
	}
	if thermal.Healthy {
		thermal.Message = "no temperature limit is set"
		if n.MaxTemperatureC > 0 {
			thermal.Message = fmt.Sprintf("every GPU is below %dC", n.MaxTemperatureC)
		}
	}
	degraded := degradedResult(devices, degradedOut)

	n.mu.Lock()
	n.devices, n.byPCI = devices, byPCI
	n.mu.Unlock()
	return []Result{missing, memory, thermal, degraded}, nil
}

// memoryCoverage says which memory-error signals the GPUs reported. A healthy
// result says what it rests on, so "healthy" is never read as "checked" when
// the GPU reports nothing to check.
func memoryCoverage(out, remapped string) string {
	eccSeen, retireSeen := false, false
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Split(line, ",")
		if len(f) != 7 {
			continue
		}
		if _, ok := number(strings.TrimSpace(f[5])); ok {
			eccSeen = true
		}
		if v := strings.ToLower(strings.TrimSpace(f[6])); v == "yes" || v == "no" {
			retireSeen = true
		}
	}
	return covered(map[string]bool{
		"ECC errors": eccSeen, "page retirement": retireSeen, "row remapping": strings.Contains(remapped, "GPU-")})
}

// degradedResult turns the slow-GPU query into the GPUDegraded result.
func degradedResult(devices []string, out string) Result {
	slow, linkSeen, slowdownSeen := degradedGPUs(out)
	res := healthy(ConditionGPUDegraded, covered(map[string]bool{
		"PCIe link width": linkSeen, "hardware slowdown": slowdownSeen}))
	var parts []string
	for _, uuid := range devices {
		if why := slow[uuid]; why != "" {
			parts = append(parts, "GPU "+uuid+": "+why)
			res.FaultyDevices = append(res.FaultyDevices, uuid)
		}
	}
	if len(parts) > 0 {
		res.Healthy, res.Reason, res.Message = false, "GPURunningSlow", strings.Join(parts, ". ")
	}
	return res
}

// covered words which signals the GPUs reported and which they did not.
func covered(signals map[string]bool) string {
	var seen, absent []string
	for name, ok := range signals {
		if ok {
			seen = append(seen, name)
		} else {
			absent = append(absent, name)
		}
	}
	slices.Sort(seen)
	slices.Sort(absent)
	switch {
	case len(seen) == 0:
		return "not checked: the GPUs do not report " + strings.Join(absent, ", ")
	case len(absent) == 0:
		return "checked " + strings.Join(seen, ", ")
	}
	return "checked " + strings.Join(seen, ", ") + "; not reported by the GPUs: " + strings.Join(absent, ", ")
}

// seenCount returns the most GPUs this node has shown, counting now, and
// records a new high. Delete the file after removing hardware on purpose.
func (n *NvidiaSmi) seenCount(now int) int {
	if n.CountPath == "" {
		return now
	}
	seen := 0
	if data, err := os.ReadFile(n.CountPath); err == nil {
		seen, _ = strconv.Atoi(strings.TrimSpace(string(data)))
	}
	if now > seen {
		_ = os.WriteFile(n.CountPath, []byte(strconv.Itoa(now)+"\n"), 0o600)
		return now
	}
	return seen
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
