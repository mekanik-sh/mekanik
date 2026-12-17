package checks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func results(t *testing.T, c Check) map[string]Result {
	t.Helper()
	rs, err := c.Run(context.Background())
	if err != nil {
		t.Fatalf("%s: %v", c.Name(), err)
	}
	out := map[string]Result{}
	for _, r := range rs {
		out[r.Condition] = r
	}
	return out
}

func echo(lines ...string) []string {
	return []string{"sh", "-c", "cat <<'EOT'\n" + strings.Join(lines, "\n") + "\nEOT\n: "}
}

func TestNvidiaSmi(t *testing.T) {
	healthyLines := []string{
		"0, GPU-aaa, 00000000:3B:00.0, NVIDIA A100-SXM4-80GB, 41, 0, No",
		"1, GPU-bbb, 00000000:5E:00.0, NVIDIA A100-SXM4-80GB, 43, [N/A], [N/A]",
	}
	cases := []struct {
		name     string
		lines    []string
		expected int
		bad      map[string]string // condition -> reason
		faulty   string
	}{
		{name: "healthy", lines: healthyLines, expected: 2},
		{name: "one GPU short", lines: healthyLines[:1], expected: 2, bad: map[string]string{ConditionGPUMissing: "GPUCountLow"}},
		{name: "no GPUs at all", lines: nil, bad: map[string]string{ConditionGPUMissing: "GPUCountLow"}},
		{name: "too hot", lines: []string{healthyLines[0], "1, GPU-bbb, 00000000:5E:00.0, NVIDIA A100, 95, 0, No"},
			expected: 2, bad: map[string]string{ConditionGPUThermal: "GPUTooHot"}, faulty: "GPU-bbb"},
		{name: "uncorrectable ECC", lines: []string{"0, GPU-aaa, 00000000:3B:00.0, NVIDIA A100, 41, 3, No"},
			bad: map[string]string{ConditionGPUMemoryError: "UncorrectableMemoryError"}, faulty: "GPU-aaa"},
		{name: "page retirement pending", lines: []string{"0, GPU-aaa, 00000000:3B:00.0, Tesla V100, 41, 0, Yes"},
			bad: map[string]string{ConditionGPUMemoryError: "UncorrectableMemoryError"}, faulty: "GPU-aaa"},
		{name: "GPU the driver cannot read", lines: []string{healthyLines[0], "1, [Unknown Error], 00000000:5E:00.0, [Unknown Error], [Unknown Error], [Unknown Error], [Unknown Error]"},
			expected: 2, bad: map[string]string{ConditionGPUMissing: "GPUUnreadable"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := &NvidiaSmi{CheckName: "gpu", Command: echo(tc.lines...), ExpectedCount: tc.expected, MaxTemperatureC: 90}
			got := results(t, n)
			for _, cond := range n.Conditions() {
				res, ok := got[cond]
				if !ok {
					t.Fatalf("no result for %s", cond)
				}
				wantReason, wantBad := tc.bad[cond]
				if res.Healthy == wantBad || (wantBad && res.Reason != wantReason) {
					t.Errorf("%s: healthy=%v reason=%q, want bad=%v reason=%q (%s)", cond, res.Healthy, res.Reason, wantBad, wantReason, res.Message)
				}
				if wantBad && tc.faulty != "" && strings.Join(res.FaultyDevices, ",") != tc.faulty {
					t.Errorf("%s: faulty=%v, want %s", cond, res.FaultyDevices, tc.faulty)
				}
			}
		})
	}

	n := &NvidiaSmi{CheckName: "gpu", Command: echo(healthyLines...)}
	results(t, n)
	if got := n.UUIDForPCI("PCI:0000:5e:00"); got != "GPU-bbb" {
		t.Errorf("UUIDForPCI = %q, want GPU-bbb", got)
	}

	// Fail closed: a missing binary, a failing binary and garbage output are all errors.
	for name, cmd := range map[string][]string{
		"missing binary": {"/nonexistent/nvidia-smi"},
		"non-zero exit":  {"sh", "-c", "echo 'NVIDIA-SMI has failed because it could not communicate with the NVIDIA driver'; exit 9; :"},
		"garbage output": echo("this is not csv"),
	} {
		_, err := (&NvidiaSmi{CheckName: "gpu", Command: cmd}).Run(context.Background())
		if err == nil {
			t.Errorf("%s: expected an error", name)
		}
		if name == "missing binary" && !errors.Is(err, ErrDependencyMissing) {
			t.Errorf("missing binary: error %v is not ErrDependencyMissing", err)
		}
	}
}

func TestXid(t *testing.T) {
	boot := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	now := boot.Add(time.Hour)
	newCheck := func(families []XidFamily, model string) *Xid {
		x := NewXid("xid", "unused", 2*time.Minute, nil, []int{13}, families, model)
		x.BootTime = boot
		x.Now = func() time.Time { return now }
		x.started, x.opened = true, true // lines are fed directly
		return x
	}
	// kmsg records: prio,seq,microseconds-since-boot,flags;message
	at := func(d time.Duration, msg string) string {
		return "4,100," + itoa(d.Microseconds()) + ",-;" + msg + "\n"
	}
	fatal := "NVRM: Xid (PCI:0000:3b:00): 79, pid='<unknown>', name=<unknown>, GPU has fallen off the bus."

	x := newCheck(nil, "")
	x.scan(strings.NewReader(
		at(10*time.Second, "NVRM: Xid (PCI:0000:3b:00): 13, pid=1, Graphics Exception") + // ignored code
			at(20*time.Second, "NVRM: Xid (PCI:0000:3b:00): 31, pid=1, MMU fault") + // not in the fatal set
			at(30*time.Minute, fatal) + // fatal, but 30 minutes ago
			at(40*time.Minute, "usb 1-1: new high-speed USB device")))
	if r := results(t, x)[ConditionGPUXidError]; !r.Healthy {
		t.Errorf("old, ignored and non-fatal codes must not fail the node: %+v", r)
	}

	x.scan(strings.NewReader(at(59*time.Minute+30*time.Second, fatal)))
	r := results(t, x)[ConditionGPUXidError]
	if r.Healthy || r.Reason != "FatalXid" || strings.Join(r.FaultyDevices, ",") != "PCI:0000:3b:00" {
		t.Errorf("recent fatal Xid: %+v", r)
	}
	now = now.Add(3 * time.Minute)
	if r := results(t, x)[ConditionGPUXidError]; !r.Healthy {
		t.Errorf("the condition must clear once clearAfter has passed with no new fatal code: %+v", r)
	}

	// SXid from the NVSwitch driver, with a family override that makes its code fatal.
	fams := []XidFamily{{Match: "h100", Fatal: []int{20034}, Ignore: []int{79}}}
	sx := newCheck(fams, "NVIDIA-H100-80GB-HBM3")
	sx.scan(strings.NewReader(
		at(now.Sub(boot)-10*time.Second, fatal) + // ignored for this family
			at(now.Sub(boot)-5*time.Second, "nvidia-nvswitch0: SXid (PCI:0000:c1:00.0): 20034, Fatal, Link 30 LTSSM Fault Up")))
	if r := results(t, sx)[ConditionGPUXidError]; r.Healthy || r.Reason != "FatalSXid" {
		t.Errorf("family override: %+v", r)
	}
	if r := results(t, newCheck(fams, "Tesla-V100"))[ConditionGPUXidError]; !r.Healthy {
		t.Errorf("override must not apply to another model: %+v", r)
	}

	// Fail closed when the kernel log cannot be read.
	missing := NewXid("xid", filepath.Join(t.TempDir(), "no-such-kmsg"), time.Minute, nil, nil, nil, "")
	if _, err := missing.Run(context.Background()); err == nil {
		t.Error("an unreadable kernel log must fail the check")
	}

	// A regular log file is followed without replaying old lines.
	path := filepath.Join(t.TempDir(), "kern.log")
	if err := os.WriteFile(path, []byte("boot noise\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	live := NewXid("xid", path, time.Minute, nil, nil, nil, "")
	if r := results(t, live)[ConditionGPUXidError]; !r.Healthy {
		t.Fatalf("clean log: %+v", r)
	}
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString(fatal + "\n")
	_ = f.Close()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if r := results(t, live)[ConditionGPUXidError]; !r.Healthy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a fatal Xid appended to the log was never noticed")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestXidLatch(t *testing.T) {
	dir := t.TempDir()
	bootID := filepath.Join(dir, "boot_id")
	state := filepath.Join(dir, "xid.json")
	if err := os.WriteFile(bootID, []byte("boot-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	newCheck := func() *Xid {
		x := NewXid("xid", "unused", 0, nil, nil, nil, "")
		x.Now = func() time.Time { return now }
		x.StatePath, x.BootIDPath = state, bootID
		x.started, x.opened = true, true
		x.load()
		return x
	}
	line := func(pci string, code int) string {
		return "NVRM: Xid (PCI:" + pci + "): " + itoa(int64(code)) + ", pid=1\n"
	}
	devices := func(x *Xid) string {
		return strings.Join(results(t, x)[ConditionGPUXidError].FaultyDevices, ",")
	}

	x := newCheck()
	x.scan(strings.NewReader(line("0000:3b:00", 79)))
	now = now.Add(time.Minute)
	x.scan(strings.NewReader(line("0000:5e:00", 48)))
	if got := devices(x); got != "PCI:0000:3b:00,PCI:0000:5e:00" {
		t.Fatalf("both failing GPUs must be blamed, got %q", got)
	}
	now = now.Add(24 * time.Hour)
	if got := devices(x); got != "PCI:0000:3b:00,PCI:0000:5e:00" {
		t.Fatalf("a fatal Xid must not clear because time passed, got %q", got)
	}

	// Resetting one GPU clears that GPU only.
	x.DevicesReset(now, func(pci string) bool { return pci == "PCI:0000:5e:00" })
	if got := devices(x); got != "PCI:0000:3b:00" {
		t.Fatalf("after resetting 5e: %q", got)
	}

	// An agent restart in the same boot keeps the latch, and a replay of the
	// kernel log does not bring back what a reset cleared.
	restarted := newCheck()
	restarted.BootTime = now.Add(-48 * time.Hour)
	restarted.scan(strings.NewReader("4,1,60000000,-;" + line("0000:5e:00", 48)))
	if got := devices(restarted); got != "PCI:0000:3b:00" {
		t.Fatalf("after agent restart: %q", got)
	}

	// A new fatal code after the reset latches again.
	restarted.BootTime = time.Time{}
	now = now.Add(time.Minute)
	restarted.scan(strings.NewReader(line("0000:5e:00", 48)))
	if got := devices(restarted); got != "PCI:0000:3b:00,PCI:0000:5e:00" {
		t.Fatalf("new Xid after reset: %q", got)
	}
	restarted.DevicesReset(now, nil)
	if r := results(t, restarted)[ConditionGPUXidError]; !r.Healthy {
		t.Fatalf("resetting every device must clear everything: %+v", r)
	}

	// A reboot clears the latch.
	x = newCheck()
	x.scan(strings.NewReader(line("0000:3b:00", 79)))
	if err := os.WriteFile(bootID, []byte("boot-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := results(t, newCheck())[ConditionGPUXidError]; !r.Healthy {
		t.Fatalf("a reboot must clear latched codes: %+v", r)
	}
}

func TestNvidiaSmiRowRemappingAndCount(t *testing.T) {
	gpus := "0, GPU-aaa, 00000000:3B:00.0, NVIDIA H100, 41, 0, [N/A]\n1, GPU-bbb, 00000000:5E:00.0, NVIDIA H100, 43, 0, [N/A]\n"
	n := &NvidiaSmi{CheckName: "gpu", CountPath: filepath.Join(t.TempDir(), "count")}
	memory := func(remapped string) Result {
		t.Helper()
		rs, err := n.evaluate(gpus, remapped, "")
		if err != nil {
			t.Fatal(err)
		}
		return rs[1]
	}
	for _, unsupported := range []string{"", "No devices were found\n", "GPU-aaa, [N/A], [N/A]\n", "GPU-aaa, No, No\nGPU-bbb, No, No\n"} {
		if r := memory(unsupported); !r.Healthy {
			t.Errorf("remapped rows %q must be healthy: %+v", unsupported, r)
		}
	}
	if r := memory("GPU-aaa, No, No\nGPU-bbb, Yes, No\n"); r.Healthy || r.Reason != "RowRemapPending" || strings.Join(r.FaultyDevices, ",") != "GPU-bbb" {
		t.Errorf("pending remap: %+v", r)
	}
	if r := memory("GPU-aaa, No, Yes\nGPU-bbb, No, No\n"); r.Healthy || r.Reason != "RowRemapFailure" || strings.Join(r.FaultyDevices, ",") != "GPU-aaa" {
		t.Errorf("failed remap: %+v", r)
	}

	// With no expected count, a node that had two GPUs and now shows one is missing one.
	rs, err := n.evaluate(strings.SplitAfter(gpus, "\n")[0], "", "")
	if err != nil {
		t.Fatal(err)
	}
	if rs[0].Healthy || rs[0].Reason != "GPUCountLow" {
		t.Errorf("a GPU that disappeared must be noticed: %+v", rs[0])
	}
}

func TestNvidiaSmiDegradedAndCoverage(t *testing.T) {
	gpus := "0, GPU-aaa, 00000000:3B:00.0, NVIDIA H100, 41, 0, [N/A]\n1, GPU-bbb, 00000000:5E:00.0, NVIDIA H100, 43, 0, [N/A]\n"
	n := &NvidiaSmi{CheckName: "gpu", MaxTemperatureC: 90}
	run := func(remapped, degraded string) (memory, slow Result) {
		t.Helper()
		rs, err := n.evaluate(gpus, remapped, degraded)
		if err != nil {
			t.Fatal(err)
		}
		return rs[1], rs[3]
	}

	_, slow := run("", "GPU-aaa, 16, 16, Not Active, Not Active, Not Active\nGPU-bbb, 16, 16, Not Active, Not Active, Not Active\n")
	if !slow.Healthy || slow.Message != "checked PCIe link width, hardware slowdown" {
		t.Errorf("full-width links and no slowdown must be healthy and say what was checked: %+v", slow)
	}
	_, slow = run("", "GPU-aaa, 16, 16, Not Active, Not Active, Not Active\nGPU-bbb, 8, 16, Not Active, Active, Not Active\n")
	if slow.Healthy || slow.Reason != "GPURunningSlow" || strings.Join(slow.FaultyDevices, ",") != "GPU-bbb" ||
		!strings.Contains(slow.Message, "x8") || !strings.Contains(slow.Message, "thermal slowdown") {
		t.Errorf("a narrow link and an active slowdown must blame GPU-bbb: %+v", slow)
	}
	// An old driver or card that reports none of it is not a fault, but must say so.
	for _, unsupported := range []string{"", gpus, "GPU-aaa, [N/A], [N/A], [N/A], [N/A], [N/A]\n"} {
		if _, slow = run("", unsupported); !slow.Healthy || !strings.HasPrefix(slow.Message, "not checked") {
			t.Errorf("degraded output %q must be healthy and marked as not checked: %+v", unsupported, slow)
		}
	}

	memory, _ := run("GPU-aaa, No, No\nGPU-bbb, No, No\n", "")
	if memory.Message != "checked ECC errors, row remapping; not reported by the GPUs: page retirement" {
		t.Errorf("memory coverage = %q", memory.Message)
	}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

func TestNetwork(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("class/net/eth0/operstate", "up")
	write("class/net/eth1/operstate", "up")
	write("class/net/lo/operstate", "unknown")
	for i, state := range []string{"4: ACTIVE", "4: ACTIVE", "4: ACTIVE", "1: DOWN"} {
		write("class/infiniband/rdmap"+itoa(int64(i+1))+"/ports/1/state", state)
	}

	run := func(ifaces, ports int) Result {
		n, err := NewNetwork("net", "", root, "eth*", ifaces, ports)
		if err != nil {
			t.Fatal(err)
		}
		return results(t, n)[ConditionNetworkDegraded]
	}
	if r := run(2, 3); !r.Healthy {
		t.Errorf("expected healthy: %+v", r)
	}
	if r := run(3, 0); r.Healthy {
		t.Error("a missing interface must be unhealthy")
	}
	// The post's case: the adapter is present but fewer links are up than expected.
	if r := run(0, 4); r.Healthy || !strings.Contains(r.Message, "3 of 4") {
		t.Errorf("a down RDMA port must be unhealthy: %+v", r)
	}
	if _, err := NewNetwork("net", "", root, "", 0, 0); err == nil {
		t.Error("a network check that expects nothing must be rejected")
	}
	gone, _ := NewNetwork("net", "", filepath.Join(root, "nope"), "eth*", 1, 0)
	if _, err := gone.Run(context.Background()); !errors.Is(err, ErrDependencyMissing) {
		t.Errorf("missing sysfs: err = %v, want ErrDependencyMissing", err)
	}
}

func TestExecAndFake(t *testing.T) {
	ok := &Exec{CheckName: "e", Condition: "Custom", Command: []string{"sh", "-c", "echo fine"}}
	if r := results(t, ok)["Custom"]; !r.Healthy || r.Message != "fine" {
		t.Errorf("exit 0: %+v", r)
	}
	bad := &Exec{CheckName: "e", Condition: "Custom", Command: []string{"sh", "-c", "echo broken; exit 3"}}
	if r := results(t, bad)["Custom"]; r.Healthy || !strings.Contains(r.Message, "exit 3: broken") {
		t.Errorf("exit 3: %+v", r)
	}
	if _, err := (&Exec{CheckName: "e", Condition: "Custom", Command: []string{"/no/such/tool"}}).Run(context.Background()); !errors.Is(err, ErrDependencyMissing) {
		t.Errorf("missing tool: err = %v, want ErrDependencyMissing", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := (&Exec{CheckName: "e", Condition: "Custom", Command: []string{"sleep", "30"}}).Run(ctx); err == nil {
		t.Error("a command killed by its timeout must be an error, not an unhealthy-but-ran result")
	}

	path := filepath.Join(t.TempDir(), "fake.json")
	f := &Fake{CheckName: "f", Path: path, Owned: []string{"A", "B"}}
	if got := results(t, f); !got["A"].Healthy || !got["B"].Healthy {
		t.Errorf("no file: %+v", got)
	}
	_ = os.WriteFile(path, []byte(`{"A": {"healthy": false, "message": "injected", "faultyDevices": ["GPU-1"]}}`), 0o600)
	if got := results(t, f); got["A"].Healthy || !got["B"].Healthy || got["A"].FaultyDevices[0] != "GPU-1" {
		t.Errorf("with file: %+v", got)
	}
	_ = os.WriteFile(path, []byte(`{not json`), 0o600)
	if _, err := f.Run(context.Background()); err == nil {
		t.Error("a corrupt file must be an error")
	}
}

func TestNormalizePCI(t *testing.T) {
	for in, want := range map[string]string{
		"PCI:0000:3b:00": "0000:3b:00", "00000000:3B:00.0": "0000:3b:00", "0000:c1:00.0": "0000:c1:00",
	} {
		if got := NormalizePCI(in); got != want {
			t.Errorf("NormalizePCI(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGPUTest(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "gputest")
	calls := filepath.Join(dir, "calls")
	write := func(report string, exit int) {
		body := fmt.Sprintf("#!/bin/sh\necho x >> %s\necho 'driver noise'\necho '%s'\nexit %d\n", calls, report, exit)
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ran := func() int {
		data, _ := os.ReadFile(calls)
		return strings.Count(string(data), "x")
	}
	now := time.Now()
	g := &GPUTest{CheckName: "t", Condition: ConditionGPUComputeError, Command: []string{script}, Every: time.Hour,
		Now: func() time.Time { return now }}
	run := func() Result {
		t.Helper()
		res, err := g.Run(context.Background())
		if err != nil || len(res) != 1 {
			t.Fatalf("run: %v %v", res, err)
		}
		return res[0]
	}

	write(`{"gpus":[{"index":0,"uuid":"GPU-a","status":"ok"},{"index":1,"uuid":"GPU-b","status":"ok"}]}`, 0)
	if r := run(); !r.Healthy || !strings.Contains(r.Message, "2 GPU(s) returned the right answer") {
		t.Fatalf("all ok: %+v", r)
	}
	// Within the hour the test is not run again, whatever it would now say.
	write(`{"gpus":[{"index":0,"uuid":"GPU-a","status":"ok"},{"index":1,"uuid":"GPU-b","status":"mismatch","detail":"1 of 8 values are wrong"}]}`, 1)
	now = now.Add(30 * time.Minute)
	if r := run(); !r.Healthy || ran() != 1 {
		t.Fatalf("must repeat the last result between runs: %+v, ran %d", r, ran())
	}
	now = now.Add(31 * time.Minute)
	r := run()
	if r.Healthy || r.Reason != "WrongResult" || len(r.FaultyDevices) != 1 || r.FaultyDevices[0] != "GPU-b" ||
		!strings.Contains(r.Message, "GPU-b: 1 of 8 values are wrong") {
		t.Fatalf("a wrong answer must blame only that GPU: %+v", r)
	}

	// No memory for the test says nothing about the GPU; it is tried again soon.
	write(`{"gpus":[{"index":0,"uuid":"GPU-a","status":"skipped","detail":"10 MiB free"}]}`, 0)
	now = now.Add(time.Hour)
	if r := run(); !r.Healthy || !strings.Contains(r.Message, "not tested: GPU-a: 10 MiB free") {
		t.Fatalf("skipped: %+v", r)
	}
	before := ran()
	now = now.Add(skippedRetry + time.Second)
	run()
	if ran() != before+1 {
		t.Fatal("a skipped test must be retried after five minutes, not an hour")
	}

	// A test that cannot run at all fails closed, and is not remembered.
	write(`{"error":"loading libcuda.so.1: not found","gpus":[]}`, 2)
	now = now.Add(time.Hour)
	if _, err := g.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "libcuda") {
		t.Fatalf("want an error naming the cause, got %v", err)
	}
	write("", 0)
	if _, err := g.Run(context.Background()); err == nil {
		t.Fatal("no report must be an error")
	}
	g.Command = []string{filepath.Join(dir, "missing")}
	if _, err := g.Run(context.Background()); !errors.Is(err, ErrDependencyMissing) {
		t.Fatalf("a missing test program must be ErrDependencyMissing, got %v", err)
	}
}
