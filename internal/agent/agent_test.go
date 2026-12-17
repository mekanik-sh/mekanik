package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/mekanik-sh/mekanik/api/v1alpha1"
	"github.com/mekanik-sh/mekanik/internal/agent/checks"
	"github.com/mekanik-sh/mekanik/internal/health"
)

// stub is a check with scripted behaviour.
type stub struct {
	name  string
	conds []string
	run   func(ctx context.Context) ([]checks.Result, error)
}

func (s *stub) Name() string                                     { return s.name }
func (s *stub) Conditions() []string                             { return s.conds }
func (s *stub) Run(ctx context.Context) ([]checks.Result, error) { return s.run(ctx) }

func byCondition(r Report) map[string]checks.Result {
	out := map[string]checks.Result{}
	for _, res := range r.Results {
		out[res.Condition] = res
	}
	return out
}

func TestRunnerFailsClosed(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	ok := func(c string) checks.Result { return checks.Result{Condition: c, Healthy: true} }
	r := &Runner{Checks: []TimedCheck{
		{Timeout: time.Second, Check: &stub{"good", []string{"Good"}, func(context.Context) ([]checks.Result, error) {
			return []checks.Result{ok("Good")}, nil
		}}},
		{Timeout: time.Second, Check: &stub{"errors", []string{"A", "B"}, func(context.Context) ([]checks.Result, error) {
			return nil, errors.New("boom")
		}}},
		{Timeout: time.Second, Check: &stub{"missing-dep", []string{"Dep"}, func(context.Context) ([]checks.Result, error) {
			return nil, fmt.Errorf("%w: tool gone", checks.ErrDependencyMissing)
		}}},
		{Timeout: 50 * time.Millisecond, Check: &stub{"slow", []string{"Slow"}, func(ctx context.Context) ([]checks.Result, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}},
		{Timeout: 50 * time.Millisecond, Check: &stub{"hung", []string{"Hung"}, func(context.Context) ([]checks.Result, error) {
			<-release // ignores its context, like a wedged driver call
			return []checks.Result{ok("Hung")}, nil
		}}},
		{Timeout: time.Second, Check: &stub{"partial", []string{"P1", "P2"}, func(context.Context) ([]checks.Result, error) {
			return []checks.Result{ok("P1")}, nil
		}}},
		{Timeout: time.Second, Check: &stub{"panics", []string{"Panic"}, func(context.Context) ([]checks.Result, error) {
			panic("nil map")
		}}},
	}}

	start := time.Now()
	report := r.RunOnce(context.Background())
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("a hung check stalled the cycle for %s", elapsed)
	}
	got := byCondition(report)
	want := map[string]string{ // condition -> reason, "" = healthy
		"Good": "", "A": "CheckFailed", "B": "CheckFailed", "Dep": "CheckDependencyMissing",
		"Slow": "CheckTimeout", "Hung": "CheckTimeout", "P1": "", "P2": "NoResult", "Panic": "CheckFailed",
	}
	for cond, reason := range want {
		res, found := got[cond]
		if !found {
			t.Errorf("%s: no result", cond)
			continue
		}
		if (reason == "") != res.Healthy || (reason != "" && res.Reason != reason) {
			t.Errorf("%s: healthy=%v reason=%q, want reason %q", cond, res.Healthy, res.Reason, reason)
		}
	}
	if report.AllHealthy() {
		t.Error("report must not be all healthy")
	}

	// The hung check is still running: the next cycle must say so, not start a second copy.
	if res := byCondition(r.RunOnce(context.Background()))["Hung"]; res.Healthy || res.Reason != "CheckHung" {
		t.Errorf("Hung on second cycle: healthy=%v reason=%q, want CheckHung", res.Healthy, res.Reason)
	}
}

func TestRunnerMergesConditionsAndResolvesDevices(t *testing.T) {
	smi := &checks.NvidiaSmi{CheckName: "gpu", Command: []string{"sh", "-c",
		`echo "0, GPU-aaa, 00000000:3B:00.0, NVIDIA A100, 41, 0, No"; echo "1, GPU-bbb, 00000000:5E:00.0, NVIDIA A100, 40, 0, No"`}}
	r := &Runner{Checks: []TimedCheck{
		{Timeout: 5 * time.Second, Check: smi},
		{Timeout: time.Second, Check: &stub{"xid-a", []string{"GPUXidError"}, func(context.Context) ([]checks.Result, error) {
			return []checks.Result{{Condition: "GPUXidError", Healthy: true}}, nil
		}}},
		{Timeout: time.Second, Check: &stub{"xid-b", []string{"GPUXidError"}, func(context.Context) ([]checks.Result, error) {
			return []checks.Result{{Condition: "GPUXidError", Reason: "FatalXid", FaultyDevices: []string{"PCI:0000:5e:00", "PCI:0000:ff:00"}}}, nil
		}}},
	}}
	r.RunOnce(context.Background()) // first cycle populates the inventory
	report := r.RunOnce(context.Background())
	if res := byCondition(report)["GPUXidError"]; res.Healthy {
		t.Error("an unhealthy result must win over a healthy one for the same condition")
	}
	if strings.Join(report.Devices, ",") != "GPU-aaa,GPU-bbb" {
		t.Errorf("devices = %v", report.Devices)
	}
	if strings.Join(report.Faulty, ",") != "GPU-bbb" {
		t.Errorf("faulty = %v, want the PCI address resolved to GPU-bbb and the unknown one dropped", report.Faulty)
	}
}

func newReporter(t *testing.T, objs ...client.Object) (*Reporter, client.Client, *time.Time) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&corev1.Node{}, &v1alpha1.NodeRemediation{}).Build()
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	return &Reporter{Client: c, NodeName: "n1", Now: func() time.Time { return now }}, c, &now
}

func TestPublishWritesConditionsAndAnnotations(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Status: corev1.NodeStatus{
		Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
	}}
	rep, c, now := newReporter(t, node)
	ctx := context.Background()
	get := func() *corev1.Node {
		n := &corev1.Node{}
		if err := c.Get(ctx, types.NamespacedName{Name: "n1"}, n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	good := Report{Results: []checks.Result{{Condition: "GPUXidError", Healthy: true, Reason: "GPUXidErrorHealthy"}}, Devices: []string{"GPU-b", "GPU-a"}}
	bad := Report{Results: []checks.Result{{Condition: "GPUXidError", Reason: "FatalXid", Message: "Xid 79"}}, Devices: []string{"GPU-a", "GPU-b"}, Faulty: []string{"GPU-b"}}

	for i := 1; i <= 2; i++ {
		if err := rep.Publish(ctx, good); err != nil {
			t.Fatal(err)
		}
		if got := health.HealthyCycles(get()); got != i {
			t.Fatalf("healthy cycles = %d, want %d", got, i)
		}
	}
	n := get()
	if health.FindCondition(n, string(corev1.NodeReady)) == nil {
		t.Fatal("the kubelet's Ready condition was dropped")
	}
	cond := health.FindCondition(n, "GPUXidError")
	if cond == nil || cond.Status != corev1.ConditionFalse {
		t.Fatalf("condition = %+v, want status False", cond)
	}
	if n.Annotations[health.AnnDeviceUUIDs] != "GPU-a,GPU-b" {
		t.Errorf("device annotation = %q", n.Annotations[health.AnnDeviceUUIDs])
	}
	healthySince := cond.LastTransitionTime

	*now = now.Add(time.Minute)
	if err := rep.Publish(ctx, bad); err != nil {
		t.Fatal(err)
	}
	n = get()
	cond = health.FindCondition(n, "GPUXidError")
	if cond.Status != corev1.ConditionTrue || cond.Reason != "FatalXid" || !cond.LastTransitionTime.After(healthySince.Time) {
		t.Errorf("after failure: %+v", cond)
	}
	if health.HealthyCycles(n) != 0 || n.Annotations[health.AnnFaultyUUIDs] != "GPU-b" {
		t.Errorf("annotations after failure: %v", n.Annotations)
	}
	badSince := cond.LastTransitionTime

	*now = now.Add(time.Minute)
	if err := rep.Publish(ctx, bad); err != nil {
		t.Fatal(err)
	}
	cond = health.FindCondition(get(), "GPUXidError")
	if !cond.LastTransitionTime.Equal(&badSince) || !cond.LastHeartbeatTime.After(badSince.Time) {
		t.Errorf("unchanged status must keep its transition time and move its heartbeat: %+v", cond)
	}

	if err := rep.Publish(ctx, good); err != nil {
		t.Fatal(err)
	}
	if n = get(); health.HealthyCycles(n) != 1 || n.Annotations[health.AnnFaultyUUIDs] != "" {
		t.Errorf("annotations after recovery: %v", n.Annotations)
	}
}

func TestPodsOnFaultyDevices(t *testing.T) {
	known := []string{"GPU-a", "GPU-b"}
	held := []PodDevice{
		{Pod: "ml/train-b", Resource: "nvidia.com/gpu", ID: "GPU-b"},
		{Pod: "ml/train-a", Resource: "nvidia.com/gpu", ID: "GPU-a"},
		{Pod: "ml/shared-b", Resource: "nvidia.com/gpu", ID: "GPU-b::3"},
		{Pod: "ml/shared-a", Resource: "nvidia.com/gpu", ID: "GPU-a::0"},
		{Pod: "ml/mig", Resource: "nvidia.com/mig-1g.5gb", ID: "MIG-123"},
		{Pod: "net/sriov", Resource: "intel.com/sriov", ID: "0000:3b:02.1"},
		{Pod: "ml/train-b", Resource: "nvidia.com/gpu", ID: "GPU-b"},
	}
	got := PodsOnFaultyDevices(held, known, []string{"GPU-b"})
	want := []string{"ml/mig", "ml/shared-b", "ml/train-b"}
	if !slices.Equal(got, want) {
		t.Errorf("pods = %v, want %v: the faulty GPU's pods, shared or not, and the slice that cannot be placed", got, want)
	}
}

func TestPublishNamesPodsOnFaultyDevices(t *testing.T) {
	rep, c, _ := newReporter(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}})
	ctx := context.Background()
	annotation := func() (string, bool) {
		n := &corev1.Node{}
		if err := c.Get(ctx, types.NamespacedName{Name: "n1"}, n); err != nil {
			t.Fatal(err)
		}
		v, ok := n.Annotations[health.AnnFaultyPods]
		return v, ok
	}
	bad := Report{Results: []checks.Result{{Condition: "GPUXidError", Reason: "FatalXid"}}, Devices: []string{"GPU-a", "GPU-b"}, Faulty: []string{"GPU-b"}}
	good := Report{Results: []checks.Result{{Condition: "GPUXidError", Healthy: true}}, Devices: []string{"GPU-a", "GPU-b"}}
	var lookupErr error
	held := []PodDevice{{Pod: "ml/train-b", Resource: "nvidia.com/gpu", ID: "GPU-b"}, {Pod: "ml/train-a", Resource: "nvidia.com/gpu", ID: "GPU-a"}}
	rep.PodDevices = func(context.Context) ([]PodDevice, error) { return held, lookupErr }

	publish := func(r Report) {
		t.Helper()
		if err := rep.Publish(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	publish(bad)
	if v, _ := annotation(); v != `["ml/train-b"]` {
		t.Errorf("annotation = %q, want the one pod on GPU-b", v)
	}
	held = held[1:]
	publish(bad)
	if v, ok := annotation(); !ok || v != `[]` {
		t.Errorf("annotation = %q (present %v), want an empty list: known, and nobody is on the GPU", v, ok)
	}
	lookupErr = errors.New("kubelet socket is gone")
	publish(bad)
	if v, ok := annotation(); ok {
		t.Errorf("annotation = %q, want none when the kubelet cannot be asked, so every pod is assumed", v)
	}
	lookupErr = nil
	publish(bad)
	publish(good)
	if v, ok := annotation(); ok {
		t.Errorf("annotation = %q, want none once no device is blamed", v)
	}
}

func TestPublishRecordsWhenConditionsTurnBad(t *testing.T) {
	rep, c, now := newReporter(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}})
	ctx := context.Background()
	turned := func() []time.Time {
		n := &corev1.Node{}
		if err := c.Get(ctx, types.NamespacedName{Name: "n1"}, n); err != nil {
			t.Fatal(err)
		}
		return health.TurnedBad(n)["GPUXidError"]
	}
	bad := Report{Results: []checks.Result{{Condition: "GPUXidError", Reason: "FatalXid"}}}
	good := Report{Results: []checks.Result{{Condition: "GPUXidError", Healthy: true}}}
	for i, r := range []Report{bad, bad, good, bad, good, good, bad} {
		*now = now.Add(time.Minute)
		if err := rep.Publish(ctx, r); err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
	}
	if got := turned(); len(got) != 3 {
		t.Fatalf("turned bad %d times, want 3: staying bad is one episode, not one per cycle: %v", len(got), got)
	}
	*now = now.Add(health.TurnedBadFor + time.Hour)
	if err := rep.Publish(ctx, good); err != nil {
		t.Fatal(err)
	}
	if got := turned(); len(got) != 0 {
		t.Errorf("episodes older than a day must be forgotten: %v", got)
	}
}

func TestResetCommandTargetsFaultyDevices(t *testing.T) {
	r := &Reporter{Actions: ActionsConfig{ResetGPU: []string{"nvidia-smi", "--gpu-reset", "-i", "{devices}"}}}
	if _, _, blocked := r.resetCommand(); blocked == "" {
		t.Error("with no device visible the reset must not run")
	}
	r.devices, r.faulty = []string{"GPU-a", "GPU-b", "GPU-c"}, []string{"GPU-b"}
	argv, targets, _ := r.resetCommand()
	if strings.Join(argv, " ") != "nvidia-smi --gpu-reset -i GPU-b" || strings.Join(targets, ",") != "GPU-b" {
		t.Errorf("only the faulty GPU must be reset: %v %v", argv, targets)
	}
	r.faulty = nil
	if argv, _, _ = r.resetCommand(); strings.Join(argv, " ") != "nvidia-smi --gpu-reset -i GPU-a,GPU-b,GPU-c" {
		t.Errorf("with nothing blamed every GPU is reset: %v", argv)
	}
	r.Actions.ResetGPU = []string{"my-reset"}
	if argv, targets, _ = r.resetCommand(); len(argv) != 1 || targets != nil {
		t.Errorf("a command without the placeholder resets everything: %v %v", argv, targets)
	}

	// A reset clears the Xid latch of the GPUs it reset, and only those: a
	// GPU that has left the bus resolves to nothing and stays latched.
	log := filepath.Join(t.TempDir(), "kmsg")
	if err := os.WriteFile(log, []byte("NVRM: Xid (PCI:0000:3b:00): 48, pid=1\nNVRM: Xid (PCI:0000:ff:00): 79, pid=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	x := checks.NewXid("xid", log, 0, nil, nil, nil, "")
	runner := &Runner{Checks: []TimedCheck{{Check: x}, {Check: pciInventory{"0000:3b:00": "GPU-b"}}}}
	blamed := func() string {
		rs, err := x.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(rs[0].FaultyDevices, ",")
	}
	deadline := time.Now().Add(5 * time.Second)
	for blamed() != "PCI:0000:3b:00,PCI:0000:ff:00" {
		if time.Now().After(deadline) {
			t.Fatalf("both Xids were not picked up: %q", blamed())
		}
		time.Sleep(20 * time.Millisecond)
	}
	runner.DevicesReset(time.Now(), []string{"GPU-b"})
	if got := blamed(); got != "PCI:0000:ff:00" {
		t.Errorf("after resetting GPU-b the latch holds %q, want only the GPU that fell off the bus", got)
	}
}

type pciInventory map[string]string

func (p pciInventory) Name() string                                 { return "pci" }
func (p pciInventory) Conditions() []string                         { return nil }
func (p pciInventory) Run(context.Context) ([]checks.Result, error) { return nil, nil }
func (p pciInventory) Devices() []string                            { return nil }
func (p pciInventory) UUIDForPCI(a string) string                   { return p[checks.NormalizePCI(a)] }

func TestHandleActions(t *testing.T) {
	rem := func(name, node string, action v1alpha1.ActionType, state v1alpha1.ActionState) *v1alpha1.NodeRemediation {
		return &v1alpha1.NodeRemediation{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       v1alpha1.NodeRemediationSpec{NodeName: node, PolicyName: "p", ConditionType: "X", Actions: []v1alpha1.ActionType{action}},
			Status:     v1alpha1.NodeRemediationStatus{Phase: v1alpha1.PhaseRunning, ActionState: state},
		}
	}
	rep, c, _ := newReporter(t,
		rem("reset", "n1", v1alpha1.ActionResetGPU, v1alpha1.ActionRequested),
		rem("reboot", "n1", v1alpha1.ActionReboot, v1alpha1.ActionRequested),
		rem("other-node", "n2", v1alpha1.ActionResetGPU, v1alpha1.ActionRequested),
		rem("not-requested", "n1", v1alpha1.ActionResetGPU, v1alpha1.ActionWaiting),
	)
	rep.Actions = ActionsConfig{ResetGPU: []string{"reset-cmd"}, Timeout: metav1.Duration{Duration: time.Second}}
	var ran []string
	rep.Exec = func(_ context.Context, argv []string) (string, error) {
		ran = append(ran, argv[0])
		return "reset ok", nil
	}
	ctx := context.Background()
	for range 2 { // the second pass must not run anything again
		if err := rep.HandleActions(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(ran, ",") != "reset-cmd" {
		t.Fatalf("commands run = %v, want reset-cmd exactly once", ran)
	}
	result := func(name string) *v1alpha1.AgentActionResult {
		got := &v1alpha1.NodeRemediation{}
		if err := c.Get(ctx, types.NamespacedName{Name: name}, got); err != nil {
			t.Fatal(err)
		}
		return got.Status.AgentResult
	}
	if r := result("reset"); r == nil || !r.Succeeded || r.Message != "reset ok" {
		t.Errorf("reset result = %+v", r)
	}
	if r := result("reboot"); r == nil || r.Succeeded {
		t.Errorf("reboot with no command configured must report failure, got %+v", r)
	}
	if result("other-node") != nil || result("not-requested") != nil {
		t.Error("acted on a remediation that was not waiting on this agent")
	}

	// With a reboot command, success is reported before the command runs.
	rep2, c2, _ := newReporter(t, rem("reboot", "n1", v1alpha1.ActionReboot, v1alpha1.ActionRequested))
	rep2.Actions = ActionsConfig{Reboot: []string{"reboot-cmd"}, Timeout: metav1.Duration{Duration: time.Second}}
	rep2.Exec = func(ctx context.Context, _ []string) (string, error) {
		got := &v1alpha1.NodeRemediation{}
		if err := c2.Get(ctx, types.NamespacedName{Name: "reboot"}, got); err != nil || got.Status.AgentResult == nil || !got.Status.AgentResult.Succeeded {
			t.Errorf("result not written before the reboot command: %+v (%v)", got.Status.AgentResult, err)
		}
		return "", nil
	}
	if err := rep2.HandleActions(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestBuildChecksRejectsNoOps(t *testing.T) {
	for name, cfg := range map[string]CheckConfig{
		"unknown type":            {Type: "nope"},
		"network expects nothing": {Type: "network"},
		"exec without command":    {Type: "exec", Condition: "X"},
		"metrics without rules":   {Type: "metrics", URL: "http://x"},
		"fake without conditions": {Type: "fake", Path: "/x"},
	} {
		if _, err := BuildChecks(&Config{Checks: []CheckConfig{cfg}}, ""); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.yaml")
	if err := os.WriteFile(path, []byte("checks:\n- type: nvidia-smi\n  expectedCont: 8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Error("a misspelt field must be rejected, not ignored")
	}
}

func TestMetricsCheck(t *testing.T) {
	body := `# HELP DCGM_FI_DEV_XID_ERRORS x
DCGM_FI_DEV_XID_ERRORS{gpu="0",UUID="GPU-aaa",modelName="A \"quoted\" name"} 0
DCGM_FI_DEV_XID_ERRORS{gpu="1",UUID="GPU-bbb"} 79
DCGM_FI_DEV_GPU_TEMP{gpu="0",UUID="GPU-aaa"} 55
`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, body) }))
	defer srv.Close()
	m := &checks.Metrics{CheckName: "dcgm", URL: srv.URL, Rules: []checks.MetricRule{
		{Metric: "DCGM_FI_DEV_XID_ERRORS", Condition: "GPUXidError"},
		{Metric: "DCGM_FI_DEV_GPU_TEMP", Condition: "GPUThermal", Max: 90},
	}}
	results, err := m.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]checks.Result{}
	for _, r := range results {
		got[r.Condition] = r
	}
	if r := got["GPUXidError"]; r.Healthy || strings.Join(r.FaultyDevices, ",") != "GPU-bbb" {
		t.Errorf("xid = %+v", r)
	}
	if !got["GPUThermal"].Healthy {
		t.Errorf("thermal = %+v", got["GPUThermal"])
	}
	m.Rules = append(m.Rules, checks.MetricRule{Metric: "DCGM_GONE", Condition: "X"})
	if _, err := m.Run(context.Background()); err == nil {
		t.Error("a rule whose metric is absent must fail the check")
	}
}
