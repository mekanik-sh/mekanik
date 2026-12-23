package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mekanik-sh/mekanik/internal/agent/checks"
	"github.com/mekanik-sh/mekanik/internal/gputest"
)

const (
	checkTimeout = 20 * time.Second
	// slowPercent is how far a GPU may fall behind before the report says so.
	slowPercent = 10
	// minMemoryPercent is how much of a GPU's memory a burn-in must cover to
	// count. A GPU that is in use has little free, and most of it goes untested.
	minMemoryPercent = 50
	// checkFailed is the finding when a check that worked stops answering.
	checkFailed = "CheckFailed"
)

// logSettle is how long to wait after the burn-in, so an error the driver
// logged in its last moment is still read.
var logSettle = 2500 * time.Millisecond

// sysfsRoot is where the kernel describes its devices.
var sysfsRoot = "/sys"

type options struct {
	server       string
	expectGPUs   int
	maxTempC     int
	kernelLog    string
	nvidiaSmi    []string
	xidSince     time.Time
	fleetURL     string
	insecureHTTP bool

	burnIn      time.Duration
	sampleEvery time.Duration
	gputest     string
}

// probe runs the hardware checks and remembers what it has seen, so a GPU
// that drops off the bus can still be named.
type probe struct {
	opts options
	smi  *checks.NvidiaSmi
	xid  *checks.Xid

	uuidByPCI map[string]string
	hung      map[string]chan outcome
}

type outcome struct {
	results []checks.Result
	err     error
}

func newProbe(o options) *probe {
	p := &probe{opts: o, uuidByPCI: map[string]string{}, hung: map[string]chan outcome{},
		smi: &checks.NvidiaSmi{CheckName: nvidiaSmi, Command: o.nvidiaSmi,
			ExpectedCount: o.expectGPUs, MaxTemperatureC: o.maxTempC},
		xid: checks.NewXid("kernel log", o.kernelLog, 0, nil, nil, nil, ""),
	}
	p.xid.BootTime = checks.BootTime()
	if !o.xidSince.IsZero() {
		p.xid.DevicesReset(o.xidSince, nil)
	}
	return p
}

// runCheck gives a check a deadline it cannot ignore: a driver that hangs in
// the kernel can keep nvidia-smi from ever exiting.
func (p *probe) runCheck(ctx context.Context, c checks.Check) ([]checks.Result, error) {
	done := p.hung[c.Name()]
	if done == nil {
		done = make(chan outcome, 1)
		go func() {
			cctx, cancel := context.WithTimeout(ctx, checkTimeout)
			defer cancel()
			results, err := c.Run(cctx)
			done <- outcome{results, err}
		}()
	}
	select {
	case out := <-done:
		delete(p.hung, c.Name())
		return out.results, out.err
	case <-time.After(checkTimeout + 3*time.Second):
		p.hung[c.Name()] = done
		return nil, fmt.Errorf("%s does not answer", c.Name())
	}
}

// look runs one round of checks. It returns what is wrong now, the GPUs that
// answered (nil when nvidia-smi failed), and the outcome of each check.
func (p *probe) look(ctx context.Context) ([]Finding, []GPU, []CheckOutcome) {
	now := time.Now().UTC()
	var findings []Finding
	var outcomes []CheckOutcome
	var gpus []GPU

	results, err := p.runCheck(ctx, p.smi)
	if err == nil {
		gpus, err = p.readings(ctx)
	}
	if err == nil {
		for _, g := range gpus {
			p.uuidByPCI[g.PCI] = g.UUID
		}
	}
	xids, xidErr := p.runCheck(ctx, p.xid)
	for _, c := range []struct {
		name    string
		results []checks.Result
		err     error
	}{{p.smi.Name(), results, err}, {p.xid.Name(), xids, xidErr}} {
		if c.err != nil {
			outcomes = append(outcomes, CheckOutcome{Name: c.name, Message: oneLine(c.err.Error())})
			continue
		}
		for _, r := range c.results {
			outcomes = append(outcomes, CheckOutcome{Name: r.Condition, OK: true, Message: r.Message})
			if !r.Healthy {
				findings = append(findings, p.split(r, now)...)
			}
		}
	}
	return findings, gpus, outcomes
}

// split turns one unhealthy result into one finding per blamed GPU, each with
// only the part of the message that is about that GPU.
func (p *probe) split(r checks.Result, now time.Time) []Finding {
	base := Finding{Condition: r.Condition, Reason: r.Reason, Message: r.Message, FirstSeen: now, LastSeen: now}
	if len(r.FaultyDevices) == 0 {
		return []Finding{base}
	}
	parts := strings.FieldsFunc(strings.ReplaceAll(r.Message, ". GPU ", "\nGPU "), func(c rune) bool { return c == '\n' })
	if r.Condition == checks.ConditionGPUXidError {
		parts = strings.Split(r.Message, "; ")
	}
	var out []Finding
	for _, device := range r.FaultyDevices {
		f := base
		if strings.HasPrefix(device, "GPU-") {
			f.GPU = device
		} else {
			f.PCI = checks.NormalizePCI(device)
			f.GPU = p.uuidByPCI[f.PCI]
		}
		if len(r.FaultyDevices) > 1 {
			f.Message = "see this GPU's readings"
			for _, part := range parts {
				if strings.Contains(part, device) {
					f.Message = strings.TrimSpace(part)
					break
				}
			}
		}
		out = append(out, f)
	}
	return out
}

const readingsQuery = "index,uuid,serial,name,pci.bus_id,memory.total,vbios_version,driver_version," +
	"temperature.gpu,ecc.errors.uncorrected.volatile.total,pcie.link.width.current,pcie.link.width.max"

// readings asks the driver for each GPU's identity and sensors.
func (p *probe) readings(ctx context.Context) ([]GPU, error) {
	cctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	argv := append(slices.Clone(p.opts.nvidiaSmi), "--query-gpu="+readingsQuery, "--format=csv,noheader,nounits")
	cmd := exec.CommandContext(cctx, argv[0], argv[1:]...)
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("nvidia-smi: %w", err)
	}
	gpus := []GPU{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, ",")
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
			if strings.HasPrefix(f[i], "[") { // [N/A], [Unknown Error]
				f[i] = ""
			}
		}
		if len(f) != 12 || !strings.HasPrefix(f[1], "GPU-") {
			continue // the nvidia-smi check reports a GPU that cannot be read
		}
		g := GPU{UUID: f[1], Serial: f[2], Model: f[3], PCI: checks.NormalizePCI(f[4]), VBIOS: f[6], Driver: f[7],
			TempC: integer(f[8]), ECCErrors: integer(f[9]), LinkWidth: integer(f[10]), LinkWidthMax: integer(f[11])}
		if i := integer(f[0]); i != nil {
			g.Index = *i
		}
		if m := integer(f[5]); m != nil {
			g.MemoryMiB = *m
		}
		gpus = append(gpus, g)
	}
	return gpus, nil
}

func integer(s string) *int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return nil
	}
	return &n
}

// settle lets the kernel log reader catch up with what is already logged.
func (p *probe) settle(ctx context.Context) {
	_, _ = p.runCheck(ctx, p.xid)
	select {
	case <-ctx.Done():
	case <-time.After(300 * time.Millisecond):
	}
}

func (p *probe) snapshot(ctx context.Context) *Report {
	r := newReport(kindSnapshot, p.opts)
	if len(p.uuidByPCI) == 0 {
		p.settle(ctx)
	}
	findings, gpus, outcomes := p.look(ctx)
	if gpus != nil {
		p.addLoad(ctx, gpus)
	}
	r.Links = readLinks(sysfsRoot)
	r.Finished = time.Now().UTC()
	r.Checks, r.GPUs, r.InventoryOK = outcomes, gpus, gpus != nil
	r.Findings = findings
	r.judge()
	return r
}

// acceptance checks the server, loads every GPU while it keeps checking, and
// checks once more.
func acceptance(ctx context.Context, o options) *Report {
	p := newProbe(o)
	r := newReport(kindAcceptance, o)
	p.settle(ctx)
	findings, gpus, outcomes := p.look(ctx)
	r.add(findings)
	r.Checks, r.GPUs, r.InventoryOK = outcomes, gpus, gpus != nil
	worked := map[string]bool{}
	for _, c := range outcomes {
		worked[c.Name] = c.OK
	}
	if o.expectGPUs == 0 {
		r.NotChecked = append(r.NotChecked, "GPU count: --expect-gpus was not given")
	}

	switch {
	case !r.InventoryOK:
		r.NotChecked = append(r.NotChecked, "burn-in: nvidia-smi does not work")
	case o.burnIn <= 0:
		r.NotChecked = append(r.NotChecked, "burn-in: it was turned off")
	default:
		p.burnIn(ctx, r, worked)
	}
	r.Finished = time.Now().UTC()
	r.judge()
	return r
}

func (p *probe) burnIn(ctx context.Context, r *Report, worked map[string]bool) {
	bctx, cancel := context.WithTimeout(ctx, p.opts.burnIn+10*time.Minute)
	defer cancel()
	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		cmd := exec.CommandContext(bctx, p.opts.gputest, "--duration", p.opts.burnIn.String(), "--json")
		cmd.WaitDelay = 5 * time.Second
		out, err := cmd.Output()
		done <- result{out, err}
	}()

	observe := func() {
		findings, gpus, outcomes := p.look(ctx)
		if ctx.Err() != nil {
			return
		}
		r.add(findings)
		for _, c := range outcomes {
			if !c.OK && (worked[c.Name] || c.Name == p.smi.Name()) {
				now := time.Now().UTC()
				r.add([]Finding{{Condition: checkFailed, Reason: "StoppedAnswering", FirstSeen: now, LastSeen: now,
					Message: "worked before the burn-in, then failed: " + c.Message}})
			}
		}
		if gpus != nil {
			r.compare(gpus)
		}
	}
	ticker := time.NewTicker(p.opts.sampleEvery)
	defer ticker.Stop()
	var res result
	for running := true; running; {
		select {
		case res = <-done:
			running = false
		case <-bctx.Done():
			// gputest can hang in the driver for good; do not wait with it.
			select {
			case res = <-done:
			case <-time.After(10 * time.Second):
				res.err = errors.New("did not stop")
			}
			running = false
		case <-ticker.C:
			observe()
		}
	}
	select {
	case <-ctx.Done():
	case <-time.After(logSettle):
	}
	observe()
	if ctx.Err() != nil {
		r.NotChecked = append(r.NotChecked, "burn-in: the test was interrupted")
		return
	}

	burn := gputest.BurnReport{}
	if err := json.Unmarshal(res.out, &burn); err != nil {
		why := "it printed no report"
		if res.err != nil {
			why = res.err.Error()
		}
		r.NotChecked = append(r.NotChecked, "burn-in: gputest did not finish: "+oneLine(why))
		return
	}
	r.addBurnIn(burn)
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
