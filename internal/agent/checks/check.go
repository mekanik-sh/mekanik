// Package checks holds the hardware checks the node agent runs.
package checks

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"
)

// Condition types written by the built-in checks.
const (
	ConditionGPUMissing      = "GPUMissing"
	ConditionGPUMemoryError  = "GPUMemoryError"
	ConditionGPUThermal      = "GPUThermal"
	ConditionGPUXidError     = "GPUXidError"
	ConditionGPUDegraded     = "GPUDegraded"
	ConditionNetworkDegraded = "NetworkAdapterDegraded"
)

// Result is one condition's outcome from one check run.
type Result struct {
	Condition string
	Healthy   bool
	Reason    string
	Message   string
	// FaultyDevices names the devices to blame: hardware UUIDs, or "PCI:<address>"
	// entries the runner resolves to UUIDs.
	FaultyDevices []string
}

// Check inspects one aspect of the node.
type Check interface {
	Name() string
	// Conditions lists every condition the check owns. When the check errors
	// or times out, all of them are reported unhealthy.
	Conditions() []string
	Run(ctx context.Context) ([]Result, error)
}

// Inventory is implemented by checks that enumerate the node's devices.
type Inventory interface {
	// Devices returns the device UUIDs seen by the last successful run.
	Devices() []string
	// UUIDForPCI resolves a PCI address to a device UUID, or "".
	UUIDForPCI(address string) string
}

// ErrDependencyMissing marks a check that could not run because something it
// needs is absent. It is reported as unhealthy, never skipped.
var ErrDependencyMissing = errors.New("check dependency missing")

func healthy(condition, message string) Result {
	return Result{Condition: condition, Healthy: true, Reason: condition + "Healthy", Message: message}
}

// runCommand runs a command and returns its combined output. A binary that
// cannot be found is ErrDependencyMissing.
func runCommand(ctx context.Context, argv []string) (string, error) {
	if len(argv) == 0 {
		return "", errors.Join(ErrDependencyMissing, errors.New("no command configured"))
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	// Do not wait forever on a pipe a grandchild still holds after the kill.
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil && (errors.Is(err, exec.ErrNotFound) || strings.Contains(err.Error(), "no such file or directory")) {
		return string(out), errors.Join(ErrDependencyMissing, err)
	}
	return string(out), err
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// NormalizePCI reduces a PCI address in any of the forms the driver prints
// ("PCI:0000:3b:00", "00000000:3B:00.0") to "0000:3b:00".
func NormalizePCI(address string) string {
	a := strings.ToLower(strings.TrimSpace(address))
	a = strings.TrimPrefix(a, "pci:")
	parts := strings.Split(a, ":")
	if len(parts) != 3 {
		return a
	}
	domain, bus, dev := parts[0], parts[1], parts[2]
	if len(domain) > 4 {
		domain = domain[len(domain)-4:]
	}
	if i := strings.IndexByte(dev, '.'); i >= 0 {
		dev = dev[:i]
	}
	return domain + ":" + bus + ":" + dev
}
