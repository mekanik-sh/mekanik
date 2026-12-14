package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mekanik-sh/mekanik/internal/agent/checks"
	"github.com/mekanik-sh/mekanik/internal/health"
)

// Report is the outcome of one check cycle.
type Report struct {
	// Results holds one entry per condition, sorted by condition type.
	Results []checks.Result
	// Devices is the UUIDs of the devices present on the node.
	Devices []string
	// Faulty is the UUIDs of the devices the unhealthy results blame.
	Faulty []string
}

// AllHealthy reports whether every condition is healthy.
func (r Report) AllHealthy() bool {
	for _, res := range r.Results {
		if !res.Healthy {
			return false
		}
	}
	return len(r.Results) > 0
}

// Runner runs the checks and fails closed: a check that errors, overruns its
// timeout, is still hung from an earlier cycle, or returns nothing for a
// condition it owns makes that condition unhealthy.
type Runner struct {
	Checks []TimedCheck

	mu      sync.Mutex
	running map[string]bool
}

type outcome struct {
	results []checks.Result
	err     error
}

// RunOnce runs every check concurrently and merges the results.
func (r *Runner) RunOnce(ctx context.Context) Report {
	all := make([][]checks.Result, len(r.Checks))
	var wg sync.WaitGroup
	for i, c := range r.Checks {
		wg.Go(func() { all[i] = r.runCheck(ctx, c) })
	}
	wg.Wait()

	merged := map[string]checks.Result{}
	for _, results := range all {
		for _, res := range results {
			prev, seen := merged[res.Condition]
			switch {
			case !seen:
				merged[res.Condition] = res
			case prev.Healthy && !res.Healthy:
				merged[res.Condition] = res
			case !prev.Healthy && !res.Healthy:
				prev.Message = strings.TrimSpace(prev.Message + "; " + res.Message)
				prev.FaultyDevices = append(prev.FaultyDevices, res.FaultyDevices...)
				merged[res.Condition] = prev
			}
		}
	}

	var report Report
	for _, c := range r.Checks {
		if inv, ok := c.Check.(checks.Inventory); ok {
			report.Devices = append(report.Devices, inv.Devices()...)
		}
	}
	for _, res := range merged {
		if !res.Healthy {
			for _, dev := range res.FaultyDevices {
				if uuid := r.resolveDevice(dev); uuid != "" {
					report.Faulty = append(report.Faulty, uuid)
				}
			}
		}
		report.Results = append(report.Results, res)
	}
	slices.SortFunc(report.Results, func(a, b checks.Result) int { return strings.Compare(a.Condition, b.Condition) })
	report.Devices = health.SplitList(health.JoinList(report.Devices))
	report.Faulty = health.SplitList(health.JoinList(report.Faulty))
	return report
}

// resolveDevice maps a "PCI:<address>" blame to a UUID; UUIDs pass through.
func (r *Runner) resolveDevice(dev string) string {
	if !strings.HasPrefix(strings.ToUpper(dev), "PCI:") {
		return dev
	}
	for _, c := range r.Checks {
		if inv, ok := c.Check.(checks.Inventory); ok {
			if uuid := inv.UUIDForPCI(dev); uuid != "" {
				return uuid
			}
		}
	}
	return ""
}

// DevicesReset tells every check that latches faults that devices were reset.
// A nil list means every device.
func (r *Runner) DevicesReset(at time.Time, uuids []string) {
	var match func(pci string) bool
	if uuids != nil {
		set := map[string]bool{}
		for _, u := range uuids {
			set[u] = true
		}
		// A device that no longer resolves has left the bus: it was not reset.
		match = func(pci string) bool { return set[r.resolveDevice(pci)] }
	}
	for _, c := range r.Checks {
		if l, ok := c.Check.(interface {
			DevicesReset(time.Time, func(string) bool)
		}); ok {
			l.DevicesReset(at, match)
		}
	}
}

func (r *Runner) runCheck(ctx context.Context, c TimedCheck) []checks.Result {
	name := c.Name()
	r.mu.Lock()
	if r.running == nil {
		r.running = map[string]bool{}
	}
	if r.running[name] {
		r.mu.Unlock()
		return failAll(c, "CheckHung", fmt.Sprintf("check %s is still running from an earlier cycle", name))
	}
	r.running[name] = true
	r.mu.Unlock()

	cctx, cancel := context.WithTimeout(ctx, c.Timeout)
	done := make(chan outcome, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- outcome{err: fmt.Errorf("check panicked: %v", p)}
			}
			r.mu.Lock()
			delete(r.running, name)
			r.mu.Unlock()
			cancel()
		}()
		results, err := c.Run(cctx)
		done <- outcome{results, err}
	}()

	// The check is told to stop at its timeout; if it ignores that, stop
	// waiting shortly after rather than hanging the whole cycle with it.
	timer := time.NewTimer(c.Timeout + time.Second)
	defer timer.Stop()
	var out outcome
	select {
	case out = <-done:
	case <-timer.C:
		return failAll(c, "CheckTimeout", fmt.Sprintf("check %s did not finish within %s", name, c.Timeout))
	}

	if out.err != nil {
		reason := "CheckFailed"
		switch {
		case errors.Is(out.err, context.DeadlineExceeded) || cctx.Err() == context.DeadlineExceeded:
			reason = "CheckTimeout"
		case errors.Is(out.err, checks.ErrDependencyMissing):
			reason = "CheckDependencyMissing"
		}
		return failAll(c, reason, fmt.Sprintf("check %s: %v", name, out.err))
	}
	got := map[string]bool{}
	for _, res := range out.results {
		got[res.Condition] = true
	}
	for _, cond := range c.Conditions() {
		if !got[cond] {
			out.results = append(out.results, checks.Result{Condition: cond, Reason: "NoResult",
				Message: fmt.Sprintf("check %s returned nothing for %s", name, cond)})
		}
	}
	return out.results
}

func failAll(c TimedCheck, reason, message string) []checks.Result {
	conds := c.Conditions()
	out := make([]checks.Result, 0, len(conds))
	for _, cond := range conds {
		out = append(out, checks.Result{Condition: cond, Reason: reason, Message: message})
	}
	return out
}
