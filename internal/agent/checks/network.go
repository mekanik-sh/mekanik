package checks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Network checks that the expected number of network interfaces and RDMA
// ports are up. RDMA ports cover EFA, InfiniBand and RoCE devices alike.
type Network struct {
	CheckName string
	Condition string
	// SysfsRoot is normally /sys; the agent must share the host network namespace.
	SysfsRoot string
	// InterfaceGlob selects interfaces under class/net, for example "eth*".
	InterfaceGlob      string
	ExpectedInterfaces int
	// ExpectedRDMAPorts is how many ports under class/infiniband must be ACTIVE.
	ExpectedRDMAPorts int
}

// NewNetwork builds the check. A check with nothing to expect would always
// pass, so it is rejected.
func NewNetwork(name, condition, sysfsRoot, glob string, interfaces, rdmaPorts int) (*Network, error) {
	if interfaces <= 0 && rdmaPorts <= 0 {
		return nil, errors.New("network check needs expectedInterfaces or expectedRDMAPorts")
	}
	if interfaces > 0 && glob == "" {
		return nil, errors.New("network check with expectedInterfaces needs interfaceGlob")
	}
	if condition == "" {
		condition = ConditionNetworkDegraded
	}
	if sysfsRoot == "" {
		sysfsRoot = "/sys"
	}
	return &Network{name, condition, sysfsRoot, glob, interfaces, rdmaPorts}, nil
}

func (n *Network) Name() string         { return n.CheckName }
func (n *Network) Conditions() []string { return []string{n.Condition} }

func (n *Network) Run(_ context.Context) ([]Result, error) {
	var problems, summary []string
	if n.ExpectedInterfaces > 0 {
		up, total, err := n.countMatching(filepath.Join("class", "net", n.InterfaceGlob, "operstate"), "up")
		if err != nil {
			return nil, err
		}
		summary = append(summary, fmt.Sprintf("%d/%d interfaces up", up, n.ExpectedInterfaces))
		if up < n.ExpectedInterfaces {
			problems = append(problems, fmt.Sprintf("%d of %d expected %s interfaces up (%d present)",
				up, n.ExpectedInterfaces, n.InterfaceGlob, total))
		}
	}
	if n.ExpectedRDMAPorts > 0 {
		active, total, err := n.countMatching(filepath.Join("class", "infiniband", "*", "ports", "*", "state"), "active")
		if err != nil {
			return nil, err
		}
		summary = append(summary, fmt.Sprintf("%d/%d RDMA ports active", active, n.ExpectedRDMAPorts))
		if active < n.ExpectedRDMAPorts {
			problems = append(problems, fmt.Sprintf("%d of %d expected RDMA ports active (%d present)",
				active, n.ExpectedRDMAPorts, total))
		}
	}
	if len(problems) > 0 {
		return []Result{{Condition: n.Condition, Reason: "LinksDown", Message: strings.Join(problems, "; ")}}, nil
	}
	return []Result{healthy(n.Condition, strings.Join(summary, ", "))}, nil
}

// countMatching counts the files matching pattern whose content contains want.
func (n *Network) countMatching(pattern, want string) (matching, total int, err error) {
	if _, err := os.Stat(filepath.Join(n.SysfsRoot, "class")); err != nil {
		return 0, 0, errors.Join(ErrDependencyMissing, err)
	}
	files, err := filepath.Glob(filepath.Join(n.SysfsRoot, pattern))
	if err != nil {
		return 0, 0, err
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue // counted as present but not up
		}
		if strings.Contains(strings.ToLower(string(data)), want) {
			matching++
		}
	}
	return matching, len(files), nil
}
