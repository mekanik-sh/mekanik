package gputest

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// Burn-in verdicts.
const (
	VerdictPass    = "PASS"
	VerdictFail    = "FAIL"
	VerdictSkipped = "SKIPPED"
)

// BurnMismatch is one wrong value found during burn-in. The value is
// computed twice, into two different areas of GPU memory.
type BurnMismatch struct {
	Pass   int    `json:"pass"`
	Index  uint64 `json:"index"`
	First  uint64 `json:"first"`
	Second uint64 `json:"second"`
	Want   uint64 `json:"want"`
}

// BurnGPU is one GPU's burn-in result.
type BurnGPU struct {
	Index   int    `json:"index"`
	UUID    string `json:"uuid,omitempty"`
	Name    string `json:"name,omitempty"`
	Verdict string `json:"verdict"`
	Detail  string `json:"detail,omitempty"`

	Passes    int    `json:"passes"`
	MemoryMiB uint64 `json:"memoryMiB"`
	Rounds    uint32 `json:"rounds,omitempty"`
	// Compared counts values computed twice and compared with each other;
	// Sampled counts those also checked against the CPU.
	Compared uint64        `json:"compared"`
	Sampled  uint64        `json:"sampled"`
	Wrong    uint64        `json:"wrong"`
	First    *BurnMismatch `json:"firstWrong,omitempty"`

	// Temperatures in Celsius; nil when the driver could not be asked.
	TempStartC *int `json:"tempStartC,omitempty"`
	TempPeakC  *int `json:"tempPeakC,omitempty"`
	// Mean time of one computation early and late in the run. A GPU that
	// slows down as it heats up shows as a rise.
	EarlyMs float64 `json:"earlyMs,omitempty"`
	LateMs  float64 `json:"lateMs,omitempty"`
	// BusyPercent is the share of the run the GPU spent computing.
	BusyPercent int `json:"busyPercent"`
}

// BurnReport is what gputest prints after a burn-in.
type BurnReport struct {
	Started  time.Time `json:"started"`
	Duration string    `json:"duration"`
	Error    string    `json:"error,omitempty"`
	GPUs     []BurnGPU `json:"gpus"`
}

// Failed reports whether any GPU failed or the burn-in could not run.
func (r *BurnReport) Failed() bool {
	if r.Error != "" {
		return true
	}
	for _, g := range r.GPUs {
		if g.Verdict == VerdictFail {
			return true
		}
	}
	return false
}

// CompareChunk checks one stretch of the two result buffers. base is the
// index of a[0]. Every value must be the same in both; every stride-th value
// is also checked against the CPU. A value wrong on both counts is counted once.
func CompareChunk(
	a, b []uint64, base, seed uint64, rounds uint32, stride uint64, pass int,
) (wrong, sampled uint64, first *BurnMismatch) {
	if stride == 0 {
		stride = 1
	}
	for i := range a {
		index := base + uint64(i)
		bad := a[i] != b[i]
		if index%stride == 0 {
			sampled++
			bad = bad || a[i] != Expected(index, seed, rounds)
		}
		if !bad {
			continue
		}
		wrong++
		if first == nil {
			first = &BurnMismatch{Pass: pass, Index: index, First: a[i], Second: b[i], Want: Expected(index, seed, rounds)}
		}
	}
	return wrong, sampled, first
}

// Limits on the rounds one computation uses.
const (
	MinRounds = 64
	MaxRounds = 1 << 22
)

// TuneRounds scales the rounds so one computation takes about the target
// time, given how long it took with the rounds it had.
func TuneRounds(rounds uint32, took, target time.Duration) uint32 {
	if took <= 0 {
		took = time.Microsecond
	}
	tuned := float64(rounds) * float64(target) / float64(took)
	switch {
	case tuned < MinRounds:
		return MinRounds
	case tuned > MaxRounds:
		return MaxRounds
	}
	return uint32(tuned)
}

// SampleStride picks which values are checked against the CPU, so that the
// CPU spends about the same effort per pass whatever the rounds.
func SampleStride(values uint64, rounds uint32) uint64 {
	const cpuRoundsPerPass = 100_000_000
	samples := uint64(cpuRoundsPerPass) / uint64(max(rounds, 1))
	samples = max(samples, 256)
	if samples >= values {
		return 1
	}
	return values / samples
}

// Text renders the report for a person.
func (r *BurnReport) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Mekanik GPU burn-in   started %s   ran %s\n", r.Started.UTC().Format(time.RFC3339), r.Duration)
	if r.Error != "" {
		fmt.Fprintf(&b, "\nCould not run: %s\n", r.Error)
	}
	for _, g := range r.GPUs {
		fmt.Fprintf(&b, "\nGPU %d   %s   %s\n", g.Index, g.Name, g.UUID)
		row := func(label, format string, args ...any) {
			fmt.Fprintf(&b, "  %-15s %s\n", label, fmt.Sprintf(format, args...))
		}
		row("verdict", "%s", g.Verdict)
		if g.Detail != "" {
			row("detail", "%s", g.Detail)
		}
		if g.Verdict == VerdictSkipped {
			continue
		}
		row("passes", "%d", g.Passes)
		row("memory tested", "%d MiB", g.MemoryMiB)
		row("values", "%d computed twice and compared, %d of them checked against the CPU", g.Compared, g.Sampled)
		row("wrong values", "%d", g.Wrong)
		if f := g.First; f != nil {
			row("first wrong", "pass %d, index %d: got %#x and %#x, want %#x", f.Pass, f.Index, f.First, f.Second, f.Want)
		}
		if g.TempStartC != nil && g.TempPeakC != nil {
			row("temperature", "%dC at start, %dC at peak", *g.TempStartC, *g.TempPeakC)
		} else {
			row("temperature", "not read")
		}
		if g.EarlyMs > 0 {
			change := math.Round(100 * (g.LateMs - g.EarlyMs) / g.EarlyMs)
			row("speed", "%.0f ms per computation early, %.0f ms late (%+.0f%%)", g.EarlyMs, g.LateMs, change+0)
		}
		row("GPU busy", "%d%% of the run", g.BusyPercent)
	}
	verdict := "PASS"
	if r.Failed() {
		verdict = "FAIL"
	}
	fmt.Fprintf(&b, "\nResult: %s\n", verdict)
	return b.String()
}
