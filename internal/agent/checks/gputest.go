package checks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/mekanik-sh/mekanik/internal/gputest"
)

// ConditionGPUComputeError is written by the gpu-test check.
const ConditionGPUComputeError = "GPUComputeError"

// skippedRetry is how soon a test that could not get memory is tried again.
const skippedRetry = 5 * time.Minute

// GPUTest runs the known-answer test (cmd/gputest) and blames each GPU that
// returned a wrong value. The test puts a short load on the GPUs, so it runs
// once when the agent starts and then every Every, and the result is
// repeated in between.
type GPUTest struct {
	CheckName string
	Condition string
	Command   []string
	Every     time.Duration
	Now       func() time.Time

	mu      sync.Mutex
	last    []Result
	nextRun time.Time
}

func (g *GPUTest) Name() string         { return g.CheckName }
func (g *GPUTest) Conditions() []string { return []string{g.Condition} }

func (g *GPUTest) Run(ctx context.Context) ([]Result, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if g.Now != nil {
		now = g.Now()
	}
	if g.last != nil && now.Before(g.nextRun) {
		return g.last, nil
	}
	out, err := runCommand(ctx, g.Command)
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || ctx.Err() != nil) {
		return nil, err
	}
	report, perr := parseGPUTest(out)
	if perr != nil {
		return nil, perr
	}
	res, skipped := g.evaluate(report, now)
	g.last, g.nextRun = []Result{res}, now.Add(g.Every)
	if skipped && g.Every > skippedRetry {
		g.nextRun = now.Add(skippedRetry)
	}
	return g.last, nil
}

// parseGPUTest reads the report, which is the last line of output that is JSON.
func parseGPUTest(out string) (*gputest.Report, error) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "{") {
			continue
		}
		report := &gputest.Report{}
		if err := json.Unmarshal([]byte(line), report); err != nil {
			return nil, fmt.Errorf("gpu test printed an unreadable report: %w", err)
		}
		if report.Error != "" {
			return nil, fmt.Errorf("gpu test could not run: %s", report.Error)
		}
		return report, nil
	}
	return nil, fmt.Errorf("gpu test printed no report: %s", firstLine(out))
}

func (g *GPUTest) evaluate(report *gputest.Report, now time.Time) (Result, bool) {
	var bad, skippedNotes []string
	var faulty []string
	passed := 0
	reason := ""
	for _, gpu := range report.GPUs {
		id := gpu.UUID
		if id == "" {
			id = fmt.Sprintf("GPU %d", gpu.Index)
		}
		switch gpu.Status {
		case gputest.StatusOK:
			passed++
		case gputest.StatusSkipped:
			skippedNotes = append(skippedNotes, id+": "+gpu.Detail)
		default:
			bad = append(bad, id+": "+gpu.Detail)
			if gpu.UUID != "" {
				faulty = append(faulty, gpu.UUID)
			}
			if gpu.Status == gputest.StatusMismatch {
				reason = "WrongResult"
			} else if reason == "" {
				reason = "TestFailed"
			}
		}
	}
	at := now.UTC().Format(time.RFC3339)
	if len(bad) > 0 {
		return Result{Condition: g.Condition, Reason: reason, FaultyDevices: faulty,
			Message: fmt.Sprintf("known-answer test at %s: %s", at, strings.Join(bad, ". "))}, false
	}
	msg := fmt.Sprintf("%d GPU(s) returned the right answer to the known-answer test at %s", passed, at)
	switch {
	case len(report.GPUs) == 0:
		msg = "not checked: the driver lists no GPU"
	case len(skippedNotes) > 0:
		msg = fmt.Sprintf("%d GPU(s) passed at %s; not tested: %s", passed, at, strings.Join(skippedNotes, ". "))
	}
	return healthy(g.Condition, msg), len(skippedNotes) > 0
}
