package main

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Load is what a GPU was doing at the moment of the report. A field is
// missing when the card or its driver does not report it.
type Load struct {
	GPUPct      *int     `json:"gpuPct,omitempty"`
	MemUsedMiB  *int     `json:"memUsedMiB,omitempty"`
	PowerW      *float64 `json:"powerW,omitempty"`
	PowerLimitW *float64 `json:"powerLimitW,omitempty"`
	ClockMHz    *int     `json:"clockMHz,omitempty"`
	ClockMaxMHz *int     `json:"clockMaxMHz,omitempty"`
}

// Link is one network port. Its counters only grow, until the server or the
// port's driver restarts.
type Link struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"` // "ethernet", or "rdma" for InfiniBand and RoCE
	Up     bool   `json:"up"`
	Mbps   int    `json:"mbps,omitempty"`
	Downs  *int64 `json:"downs,omitempty"` // how often the link was lost
	Errors *int64 `json:"errors,omitempty"`
	Bytes  *int64 `json:"bytes,omitempty"` // sent and received
}

const loadQuery = "uuid,utilization.gpu,memory.used,power.draw,enforced.power.limit,clocks.current.sm,clocks.max.sm"

// addLoad fills in what each GPU is doing. It is extra information: a driver
// that cannot answer is no fault, and the health checks notice a dead one.
func (p *probe) addLoad(ctx context.Context, gpus []GPU) {
	cctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	argv := append(slices.Clone(p.opts.nvidiaSmi), "--query-gpu="+loadQuery, "--format=csv,noheader,nounits")
	cmd := exec.CommandContext(cctx, argv[0], argv[1:]...)
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.Output()
	if err != nil {
		return
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		f := strings.Split(line, ",")
		if len(f) != 7 {
			continue
		}
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		l := Load{GPUPct: integer(f[1]), MemUsedMiB: integer(f[2]), PowerW: decimal(f[3]), PowerLimitW: decimal(f[4]),
			ClockMHz: integer(f[5]), ClockMaxMHz: integer(f[6])}
		i := slices.IndexFunc(gpus, func(g GPU) bool { return g.UUID == f[0] })
		if i >= 0 && l != (Load{}) {
			gpus[i].Load = &l
		}
	}
}

func decimal(s string) *float64 {
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return nil
	}
	return &n
}

// readLinks lists the network ports that belong to hardware, from sysfs.
// Bridges, tunnels and container interfaces are left out.
func readLinks(sysfs string) []Link {
	read := func(parts ...string) string {
		b, _ := os.ReadFile(filepath.Join(parts...))
		return strings.TrimSpace(string(b))
	}
	// sum adds up counters, and is nil when none of them exists.
	sum := func(scale int64, dir string, names ...string) *int64 {
		total, found := int64(0), false
		for _, name := range names {
			n, err := strconv.ParseInt(read(dir, name), 10, 64)
			if err == nil && n >= 0 && n <= (math.MaxInt64-total)/scale {
				total, found = total+n*scale, true
			}
		}
		if !found {
			return nil
		}
		return &total
	}
	var out []Link
	nets, _ := filepath.Glob(filepath.Join(sysfs, "class", "net", "*"))
	for _, dir := range nets {
		if _, err := os.Stat(filepath.Join(dir, "device")); err != nil {
			continue
		}
		l := Link{Name: filepath.Base(dir), Kind: "ethernet", Up: read(dir, "operstate") == "up",
			Downs: sum(1, dir, "carrier_down_count"), Errors: sum(1, filepath.Join(dir, "statistics"), "rx_errors", "tx_errors"),
			Bytes: sum(1, filepath.Join(dir, "statistics"), "rx_bytes", "tx_bytes")}
		if speed := integer(read(dir, "speed")); speed != nil && *speed > 0 { // -1 when unknown
			l.Mbps = *speed
		}
		out = append(out, l)
	}
	ports, _ := filepath.Glob(filepath.Join(sysfs, "class", "infiniband", "*", "ports", "*"))
	for _, dir := range ports {
		counters := filepath.Join(dir, "counters")
		l := Link{Name: filepath.Base(filepath.Dir(filepath.Dir(dir))) + "/" + filepath.Base(dir), Kind: "rdma",
			Up:    strings.Contains(strings.ToUpper(read(dir, "state")), "ACTIVE"),
			Downs: sum(1, counters, "link_downed"), Errors: sum(1, counters, "symbol_error", "port_rcv_errors"),
			Bytes: sum(4, counters, "port_rcv_data", "port_xmit_data")} // counted in units of four bytes
		if rate, _, ok := strings.Cut(read(dir, "rate"), " Gb/sec"); ok {
			if gbps := decimal(rate); gbps != nil {
				l.Mbps = int(*gbps * 1000)
			}
		}
		out = append(out, l)
	}
	return out
}
