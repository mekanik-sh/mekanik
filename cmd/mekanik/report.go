package main

import (
	"bytes"
	_ "embed"
	"fmt"
	"html/template"
	"slices"
	"strings"
	"time"

	"github.com/mekanik-sh/mekanik/internal/agent/checks"
	"github.com/mekanik-sh/mekanik/internal/gputest"
)

// reportSchema names the format. Mekanik Fleet reads it, so change the name
// when a field changes meaning.
const reportSchema = "mekanik.report/v1"

const (
	kindAcceptance = "acceptance"
	kindSnapshot   = "snapshot"

	verdictPass       = "PASS"
	verdictFail       = "FAIL"
	verdictIncomplete = "INCOMPLETE"
)

// Report is the result of testing one server.
type Report struct {
	Schema      string    `json:"schema"`
	Kind        string    `json:"kind"`
	Tool        string    `json:"tool"`
	Server      string    `json:"server"`
	Started     time.Time `json:"started"`
	Finished    time.Time `json:"finished"`
	Verdict     string    `json:"verdict"`
	ExpectGPUs  int       `json:"expectGPUs,omitempty"`
	BurnIn      string    `json:"burnIn,omitempty"`
	InventoryOK bool      `json:"inventoryOK"` // false when nvidia-smi failed, so GPUs says nothing
	GPUs        []GPU     `json:"gpus"`
	Findings    []Finding `json:"findings"`
	// Warnings do not fail the server.
	Warnings   []string       `json:"warnings,omitempty"`
	NotChecked []string       `json:"notChecked,omitempty"`
	Checks     []CheckOutcome `json:"checks"`
	Links      []Link         `json:"links,omitempty"` // only in a snapshot
}

// GPU is one card: who it is, what its sensors said, how it did in the burn-in.
type GPU struct {
	Index        int              `json:"index"`
	UUID         string           `json:"uuid"`
	Serial       string           `json:"serial,omitempty"`
	Model        string           `json:"model"`
	PCI          string           `json:"pci"`
	MemoryMiB    int              `json:"memoryMiB,omitempty"`
	VBIOS        string           `json:"vbios,omitempty"`
	Driver       string           `json:"driver,omitempty"`
	TempC        *int             `json:"tempC,omitempty"`
	ECCErrors    *int             `json:"eccErrors,omitempty"`
	LinkWidth    *int             `json:"linkWidth,omitempty"`
	LinkWidthMax *int             `json:"linkWidthMax,omitempty"`
	Load         *Load            `json:"load,omitempty"` // only in a snapshot
	Verdict      string           `json:"verdict"`
	BurnIn       *gputest.BurnGPU `json:"burnIn,omitempty"`
}

// Finding is one thing that is wrong. GPU is empty when no card can be blamed.
type Finding struct {
	Condition string    `json:"condition"`
	Reason    string    `json:"reason"`
	GPU       string    `json:"gpu,omitempty"`
	PCI       string    `json:"pci,omitempty"`
	Message   string    `json:"message"`
	FirstSeen time.Time `json:"firstSeen"`
	LastSeen  time.Time `json:"lastSeen"`
}

// CheckOutcome says whether a check could run, not whether it liked what it saw.
type CheckOutcome struct {
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

func newReport(kind string, o options) *Report {
	r := &Report{Schema: reportSchema, Kind: kind, Tool: "mekanik " + version, Server: o.server,
		Started: time.Now().UTC(), ExpectGPUs: o.expectGPUs, GPUs: []GPU{}, Findings: []Finding{}}
	if o.burnIn > 0 {
		r.BurnIn = o.burnIn.String()
	}
	return r
}

// add records findings, extending one that is already known.
func (r *Report) add(findings []Finding) {
	for _, f := range findings {
		i := slices.IndexFunc(r.Findings, func(k Finding) bool {
			return k.Condition == f.Condition && k.GPU == f.GPU && k.PCI == f.PCI
		})
		if i < 0 {
			r.Findings = append(r.Findings, f)
			continue
		}
		r.Findings[i].LastSeen = f.LastSeen
	}
}

// compare reports GPUs that were there at the start and are gone now.
func (r *Report) compare(now []GPU) {
	at := time.Now().UTC()
	for _, g := range r.GPUs {
		if !slices.ContainsFunc(now, func(n GPU) bool { return n.UUID == g.UUID }) {
			r.add([]Finding{{Condition: checks.ConditionGPUMissing, Reason: "GPUDisappeared", GPU: g.UUID, PCI: g.PCI,
				Message: "present at the start, gone during the burn-in", FirstSeen: at, LastSeen: at}})
		}
	}
}

func (r *Report) addBurnIn(burn gputest.BurnReport) {
	if burn.Error != "" {
		r.NotChecked = append(r.NotChecked, "burn-in: "+oneLine(burn.Error))
		return
	}
	now := time.Now().UTC()
	speeds := map[string][]float64{} // by model
	for _, b := range burn.GPUs {
		i := slices.IndexFunc(r.GPUs, func(g GPU) bool { return g.UUID == b.UUID })
		if i < 0 {
			r.NotChecked = append(r.NotChecked, fmt.Sprintf("burn-in: tested %s, which nvidia-smi did not list", b.UUID))
			continue
		}
		r.GPUs[i].BurnIn = &b
		if b.Verdict == gputest.VerdictFail {
			f := Finding{Condition: checks.ConditionGPUComputeError, Reason: "BurnInFailed", GPU: b.UUID,
				PCI: r.GPUs[i].PCI, Message: b.Detail, FirstSeen: now, LastSeen: now}
			if b.Wrong > 0 {
				f.Reason = "WrongResult"
			}
			r.add([]Finding{f})
		}
		if b.EarlyMs > 0 && b.LateMs > b.EarlyMs*(1+slowPercent/100.0) {
			r.Warnings = append(r.Warnings, fmt.Sprintf("GPU %d became %.0f%% slower during the burn-in",
				r.GPUs[i].Index, 100*(b.LateMs/b.EarlyMs-1)))
		}
		if s := speed(b); s > 0 {
			speeds[r.GPUs[i].Model] = append(speeds[r.GPUs[i].Model], s)
		}
	}
	for _, g := range r.GPUs {
		peers := speeds[g.Model]
		if g.BurnIn == nil || speed(*g.BurnIn) == 0 || len(peers) < 3 {
			continue // too few to say which one is odd
		}
		slices.Sort(peers)
		if median := peers[len(peers)/2]; speed(*g.BurnIn) < median*(1-slowPercent/100.0) {
			r.Warnings = append(r.Warnings, fmt.Sprintf("GPU %d is %.0f%% slower than the other %s cards in this server",
				g.Index, 100*(1-speed(*g.BurnIn)/median), g.Model))
		}
	}
}

// speed is work per millisecond, comparable between GPUs that were given
// different amounts of it.
func speed(b gputest.BurnGPU) float64 {
	if b.LateMs <= 0 {
		return 0
	}
	return float64(b.MemoryMiB) * float64(b.Rounds) / b.LateMs
}

// judge sets the verdicts. A server passes only when everything was tested:
// a check that could not run never counts as a pass.
func (r *Report) judge() {
	for _, c := range r.Checks {
		if !c.OK {
			r.NotChecked = append(r.NotChecked, c.Name+": "+c.Message)
		} else if _, absent, ok := strings.Cut(c.Message, "not reported by the GPUs: "); ok {
			r.NotChecked = append(r.NotChecked, "these GPUs do not report: "+absent)
		} else if reason, ok := strings.CutPrefix(c.Message, "not checked: "); ok {
			r.NotChecked = append(r.NotChecked, c.Name+": "+reason)
		}
	}
	complete := r.InventoryOK && len(r.GPUs) > 0 &&
		!slices.ContainsFunc(r.Checks, func(c CheckOutcome) bool { return !c.OK })
	for i := range r.GPUs {
		g := &r.GPUs[i]
		burned := g.BurnIn != nil && g.BurnIn.Verdict == gputest.VerdictPass
		little := burned && int(g.BurnIn.MemoryMiB)*100 < g.MemoryMiB*minMemoryPercent
		if little {
			r.NotChecked = append(r.NotChecked, fmt.Sprintf("burn-in of GPU %d: covered only %d of %d MiB of its memory",
				g.Index, g.BurnIn.MemoryMiB, g.MemoryMiB))
		}
		switch {
		case slices.ContainsFunc(r.Findings, func(f Finding) bool { return f.GPU == g.UUID }):
			g.Verdict = verdictFail
		case r.Kind == kindAcceptance && (!burned || little):
			g.Verdict, complete = verdictIncomplete, false
			if g.BurnIn != nil && !burned {
				r.NotChecked = append(r.NotChecked, fmt.Sprintf("burn-in of GPU %d: %s", g.Index, g.BurnIn.Detail))
			}
		default:
			g.Verdict = verdictPass
		}
	}
	switch {
	case len(r.Findings) > 0:
		r.Verdict = verdictFail
	case complete:
		r.Verdict = verdictPass
	default:
		r.Verdict = verdictIncomplete
	}
}

func (r *Report) summary() string {
	parts := make([]string, 0, 1+len(r.Findings))
	parts = append(parts, fmt.Sprintf("%s, %d GPU(s)", r.Verdict, len(r.GPUs)))
	for _, f := range r.Findings {
		parts = append(parts, f.Condition+" "+f.GPU)
	}
	return strings.Join(parts, "; ")
}

// FindingsFor returns what is wrong with one GPU, or with "" the findings
// that blame no GPU this report lists.
func (r *Report) FindingsFor(uuid string) []Finding {
	var out []Finding
	for _, f := range r.Findings {
		listed := slices.ContainsFunc(r.GPUs, func(g GPU) bool { return g.UUID == f.GPU })
		if (uuid != "" && f.GPU == uuid) || (uuid == "" && !listed) {
			out = append(out, f)
		}
	}
	return out
}

// Text renders the report for a terminal.
func (r *Report) Text() string {
	var b strings.Builder
	line := func(format string, args ...any) { _, _ = fmt.Fprintf(&b, format+"\n", args...) }
	line("\n%s   %s   %s", r.Server, r.Verdict, r.Finished.Format("2006-01-02 15:04 MST"))
	for _, g := range r.GPUs {
		line("\n  GPU %d  %-10s  %s  %s", g.Index, g.Verdict, g.Model, g.UUID)
		for _, f := range r.FindingsFor(g.UUID) {
			line("    %s: %s", f.Condition, f.Message)
		}
	}
	section := func(title string, items []string) {
		if len(items) == 0 {
			return
		}
		line("\n  %s", title)
		for _, item := range items {
			line("    %s", item)
		}
	}
	blameless := r.FindingsFor("")
	server := make([]string, 0, len(blameless))
	for _, f := range blameless {
		server = append(server, f.Condition+": "+f.Message)
	}
	section("Server", server)
	section("Warnings", r.Warnings)
	section("Not checked", r.NotChecked)
	line("")
	return b.String()
}

//go:embed report.html
var reportPage string

var reportTemplate = template.Must(template.New("report").Funcs(template.FuncMap{
	"lower": strings.ToLower,
	"time":  func(t time.Time) string { return t.UTC().Format("2 Jan 2006, 15:04:05 UTC") },
	"temp": func(g GPU) string {
		if g.BurnIn != nil && g.BurnIn.TempPeakC != nil {
			return fmt.Sprintf("%d °C peak", *g.BurnIn.TempPeakC)
		} else if g.TempC != nil {
			return fmt.Sprintf("%d °C", *g.TempC)
		}
		return "not reported"
	},
	"orNone": func(n *int) string {
		if n == nil {
			return "not reported"
		}
		return fmt.Sprint(*n)
	},
}).Parse(reportPage))

// HTML renders the report as one self-contained page.
func (r *Report) HTML() ([]byte, error) {
	var b bytes.Buffer
	err := reportTemplate.Execute(&b, r)
	return b.Bytes(), err
}
