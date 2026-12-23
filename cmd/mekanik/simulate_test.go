package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary also plays nvidia-smi and gputest, for four GPUs whose
// faults are set through the environment.
func TestMain(m *testing.M) {
	switch os.Getenv("MEKANIK_FAKE") {
	case "":
		os.Exit(m.Run())
	default:
		os.Exit(fake(os.Args[1:]))
	}
}

func uuid(i int) string { return fmt.Sprintf("GPU-0000000%d-1111-4222-8333-444444444444", i) }

func fake(args []string) int {
	dir, faults := os.Getenv("MEKANIK_FAKE"), os.Getenv("MEKANIK_FAULTS")
	burned := func() bool { return fileExists(filepath.Join(dir, "burned")) }
	if args[0] == "--duration" {
		_ = os.WriteFile(filepath.Join(dir, "burned"), nil, 0o600)
		if strings.Contains(faults, "xid2") {
			f, _ := os.OpenFile(filepath.Join(dir, "kmsg"), os.O_APPEND|os.O_WRONLY, 0)
			_, _ = f.WriteString("NVRM: Xid (PCI:0000:03:00): 79, GPU has fallen off the bus.\n")
			_ = f.Close()
		}
		if strings.Contains(faults, "nocuda") {
			fmt.Println(`{"error":"loading libcuda.so.1","gpus":[]}`)
			return 2
		}
		gpus, memory := []string{}, 36000
		if strings.Contains(faults, "busy") {
			memory = 1024
		}
		for i := range 4 {
			verdict, wrong, late := "PASS", 0, 2000
			if strings.Contains(faults, fmt.Sprintf("wrong%d", i)) {
				verdict, wrong = "FAIL", 3
			}
			if strings.Contains(faults, fmt.Sprintf("slow%d", i)) {
				late = 2600
			}
			gpus = append(gpus, fmt.Sprintf(`{"index":%d,"uuid":%q,"verdict":%q,"detail":"returned %d wrong value(s)",
				"passes":2,"memoryMiB":%d,"rounds":100,"compared":1000,"wrong":%d,"earlyMs":2000,"lateMs":%d}`,
				i, uuid(i), verdict, wrong, memory, wrong, late))
		}
		fmt.Printf(`{"gpus":[%s]}`, strings.Join(gpus, ","))
		return 0
	}
	if strings.Contains(faults, "nosmi") || (strings.Contains(faults, "smidies") && burned()) {
		return 9
	}
	kind, query, _ := strings.Cut(args[0], "=")
	for i := range 4 {
		if strings.Contains(faults, fmt.Sprintf("gone%d", i)) && burned() {
			continue
		}
		width := 16
		if strings.Contains(faults, fmt.Sprintf("link%d", i)) {
			width = 8
		}
		row := map[string]string{"index": fmt.Sprint(i), "uuid": uuid(i), "gpu_uuid": uuid(i),
			"serial": fmt.Sprintf("16500%d", i),
			"name":   "NVIDIA L40S", "pci.bus_id": fmt.Sprintf("00000000:0%d:00.0", i+1), "memory.total": "46068",
			"vbios_version": "95.02", "driver_version": "570.1", "temperature.gpu": "50",
			"ecc.errors.uncorrected.volatile.total": "0", "retired_pages.pending": "[N/A]",
			"utilization.gpu": "87", "memory.used": "40000", "power.draw": "301.25", "enforced.power.limit": "350.00",
			"clocks.current.sm": "2100", "clocks.max.sm": "[N/A]",
			"pcie.link.width.current": fmt.Sprint(width), "pcie.link.width.max": "16"}
		out := []string{}
		for f := range strings.SplitSeq(query, ",") {
			switch {
			case row[f] != "":
				out = append(out, row[f])
			case kind == "--query-remapped-rows":
				out = append(out, "No")
			default:
				out = append(out, "Not Active")
			}
		}
		fmt.Println(strings.Join(out, ", "))
	}
	return 0
}

// check runs "mekanik check" against the simulated server.
func check(t *testing.T, faults string, extra ...string) (int, Report, string) {
	t.Helper()
	if !strings.Contains(faults, "xid") {
		defer func(d time.Duration) { logSettle = d }(logSettle)
		logSettle = 0
	}
	dir := t.TempDir()
	t.Setenv("MEKANIK_FAKE", dir)
	t.Setenv("MEKANIK_FAULTS", faults)
	kmsg := filepath.Join(dir, "kmsg")
	if err := os.WriteFile(kmsg, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, page := filepath.Join(dir, "r.json"), filepath.Join(dir, "r.html")
	args := append([]string{"check", "--server", "node-1", "--nvidia-smi", os.Args[0], "--gputest", os.Args[0],
		"--kernel-log", kmsg, "--burn-in", "1s", "--json", out, "--report", page}, extra...)
	code := run(t.Context(), args, io.Discard, io.Discard)
	r := Report{}
	body, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatal(err)
	}
	html, _ := os.ReadFile(page)
	return code, r, string(html)
}

func TestCheckVerdicts(t *testing.T) {
	for name, tc := range map[string]struct {
		faults    string
		args      []string
		code      int
		condition string
		gpu       string
	}{
		"healthy":             {args: []string{"--expect-gpus", "4"}, code: exitPass},
		"too few GPUs":        {args: []string{"--expect-gpus", "8"}, code: exitFail, condition: "GPUMissing"},
		"wrong values":        {faults: "wrong1", code: exitFail, condition: "GPUComputeError", gpu: uuid(1)},
		"narrow PCIe link":    {faults: "link0", code: exitFail, condition: "GPUDegraded", gpu: uuid(0)},
		"GPU disappears":      {faults: "gone3", code: exitFail, condition: "GPUMissing", gpu: uuid(3)},
		"nvidia-smi dies":     {faults: "smidies", code: exitFail, condition: checkFailed},
		"no nvidia-smi":       {faults: "nosmi", code: exitIncomplete},
		"no CUDA library":     {faults: "nocuda", code: exitIncomplete},
		"little free memory":  {faults: "busy", code: exitIncomplete},
		"no burn-in":          {args: []string{"--burn-in", "0"}, code: exitIncomplete},
		"no kernel log":       {args: []string{"--kernel-log", "/does/not/exist"}, code: exitIncomplete},
		"burn-in not present": {args: []string{"--gputest", "/does/not/exist"}, code: exitIncomplete},
	} {
		t.Run(name, func(t *testing.T) {
			code, r, page := check(t, tc.faults, tc.args...)
			if code != tc.code {
				t.Fatalf("exit %d, want %d: %+v", code, tc.code, r)
			}
			if !strings.Contains(page, r.Verdict) {
				t.Error("the page does not show the verdict")
			}
			if tc.condition == "" {
				if len(r.Findings) > 0 {
					t.Fatalf("unexpected findings %+v", r.Findings)
				}
				return
			}
			if len(r.Findings) != 1 || r.Findings[0].Condition != tc.condition || r.Findings[0].GPU != tc.gpu {
				t.Fatalf("findings %+v", r.Findings)
			}
			for _, g := range r.GPUs {
				if (g.Verdict == verdictFail) != (tc.gpu != "" && g.UUID == tc.gpu) {
					t.Errorf("GPU %d is %s", g.Index, g.Verdict)
				}
			}
		})
	}
}

func TestXidDuringBurnInNamesTheGPU(t *testing.T) {
	code, r, _ := check(t, "xid2 gone2")
	if code != exitFail || len(r.Findings) != 2 {
		t.Fatalf("exit %d, findings %+v", code, r.Findings)
	}
	for _, f := range r.Findings {
		if f.GPU != uuid(2) {
			t.Errorf("%s blames %q", f.Condition, f.GPU)
		}
	}
}

func TestIgnoreXidBefore(t *testing.T) {
	for offset, want := range map[time.Duration]int{-time.Hour: exitFail, time.Hour: exitPass} {
		since := time.Now().Add(offset).Format(time.RFC3339)
		if code, r, _ := check(t, "xid2", "--ignore-xid-before", since); code != want {
			t.Errorf("ignoring errors before %s: exit %d, want %d, findings %+v", offset, code, want, r.Findings)
		}
	}
}

func TestEachGPUGetsItsOwnMessage(t *testing.T) {
	_, r, _ := check(t, "link0 link1")
	if len(r.Findings) != 2 {
		t.Fatalf("findings %+v", r.Findings)
	}
	for i, f := range r.Findings {
		if !strings.Contains(f.Message, uuid(i)) || strings.Contains(f.Message, uuid(1-i)) {
			t.Errorf("GPU %d has message %q", i, f.Message)
		}
	}
}

func TestSlowGPUIsAWarning(t *testing.T) {
	code, r, _ := check(t, "slow2")
	if code != exitPass || len(r.Warnings) != 2 {
		t.Fatalf("exit %d, warnings %q", code, r.Warnings)
	}
}

func TestSnapshotHasLoadAndLinks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MEKANIK_FAKE", dir)
	t.Setenv("MEKANIK_FAULTS", "")
	defer func(s string) { sysfsRoot = s }(sysfsRoot)
	sysfsRoot = dir
	for path, content := range map[string]string{
		"net/eth0/device/x": "", "net/eth0/operstate": "up", "net/eth0/speed": "25000", "net/eth0/carrier_down_count": "2",
		"net/eth0/statistics/rx_errors": "1", "net/eth0/statistics/tx_errors": "3",
		"net/eth0/statistics/rx_bytes": "10", "net/eth0/statistics/tx_bytes": "20",
		"net/eth1/device/x": "", "net/eth1/operstate": "down", "net/eth1/speed": "-1",
		"net/docker0/operstate":                             "up",
		"infiniband/mlx5_0/ports/1/state":                   "4: ACTIVE",
		"infiniband/mlx5_0/ports/1/rate":                    "400 Gb/sec (4X NDR)",
		"infiniband/mlx5_0/ports/1/counters/link_downed":    "7",
		"infiniband/mlx5_0/ports/1/counters/port_rcv_data":  "100",
		"infiniband/mlx5_0/ports/1/counters/port_xmit_data": "18446744073709551615",
	} {
		file := filepath.Join(dir, "class", path)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	o := options{server: "a", nvidiaSmi: []string{os.Args[0]}, kernelLog: "/does/not/exist"}
	r := newProbe(o).snapshot(t.Context())
	if len(r.GPUs) != 4 || r.GPUs[3].Load == nil {
		t.Fatalf("GPUs %+v", r.GPUs)
	}
	got, _ := json.Marshal(map[string]any{"load": r.GPUs[3].Load, "links": r.Links})
	want := `{"links":[{"name":"eth0","kind":"ethernet","up":true,"mbps":25000,"downs":2,"errors":4,"bytes":30},` +
		`{"name":"eth1","kind":"ethernet","up":false},` +
		`{"name":"mlx5_0/1","kind":"rdma","up":true,"mbps":400000,"downs":7,"bytes":400}],` +
		`"load":{"gpuPct":87,"memUsedMiB":40000,"powerW":301.25,"powerLimitW":350,"clockMHz":2100}}`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestSend(t *testing.T) {
	status, token := http.StatusAccepted, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		token = req.Header.Get("Authorization")
		w.WriteHeader(status)
	}))
	defer srv.Close()
	t.Setenv(tokenEnv, "secret")
	if code, _, _ := check(t, "", "--fleet", srv.URL); code != exitPass || token != "Bearer secret" {
		t.Fatalf("exit %d, token %q", code, token)
	}
	status = http.StatusFound
	if code, _, _ := check(t, "", "--fleet", srv.URL); code != exitDelivery {
		t.Fatalf("exit %d after a redirect", code)
	}
	if checkFleetURL("http://fleet.example.com", "x", false) == nil {
		t.Error("plain http to another machine was allowed")
	}
	if checkFleetURL("https://fleet.example.com", "", false) == nil {
		t.Error("a missing token was allowed")
	}
}
