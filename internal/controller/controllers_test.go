package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	clocktesting "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/mekanik-sh/mekanik/api/v1alpha1"
	"github.com/mekanik-sh/mekanik/internal/health"
	"github.com/mekanik-sh/mekanik/internal/remediation"
)

const cond = "GPUXidError"

var testSeq int

var _ = Describe("GPU health controllers", func() {
	var (
		clk     *clocktesting.FakeClock
		nodes   *NodeReconciler
		rems    *NodeRemediationReconciler
		pool    string
		created []client.Object
	)

	BeforeEach(func() {
		testSeq++
		pool = fmt.Sprintf("pool-%d", testSeq)
		// API timestamps have one-second resolution, so start on a whole second.
		clk = clocktesting.NewFakeClock(time.Now().Truncate(time.Second))
		rec := &events.FakeRecorder{}
		nodes = &NodeReconciler{Client: k8sClient, APIReader: k8sClient, Clock: clk, Recorder: rec}
		rems = &NodeRemediationReconciler{Client: k8sClient, APIReader: k8sClient, Clock: clk, Recorder: rec}
		created = nil
	})

	AfterEach(func() {
		for _, obj := range created {
			_ = k8sClient.Delete(ctx, obj, client.GracePeriodSeconds(0))
		}
		all := &v1alpha1.NodeRemediationList{}
		Expect(k8sClient.List(ctx, all)).To(Succeed())
		for i := range all.Items {
			_ = k8sClient.Delete(ctx, &all.Items[i])
		}
	})

	// --- helpers ---

	create := func(obj client.Object) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		created = append(created, obj)
	}
	newPolicy := func(mutate func(*v1alpha1.RemediationPolicySpec)) *v1alpha1.RemediationPolicy {
		GinkgoHelper()
		p := &v1alpha1.RemediationPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: pool},
			Spec: v1alpha1.RemediationPolicySpec{
				NodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"pool": pool}},
				Conditions: []v1alpha1.ConditionRule{{
					Type:               cond,
					TolerationDuration: &metav1.Duration{Duration: 5 * time.Minute},
					Actions:            []v1alpha1.ActionType{v1alpha1.ActionReplace},
				}},
				Replace: v1alpha1.ReplaceSpec{Strategy: v1alpha1.ReplaceDeleteNode},
			},
		}
		if mutate != nil {
			mutate(&p.Spec)
		}
		create(p)
		return p
	}
	newNode := func(suffix string, taints ...corev1.Taint) string {
		GinkgoHelper()
		name := pool + "-" + suffix
		create(&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"pool": pool}},
			Spec:       corev1.NodeSpec{Taints: taints},
		})
		return name
	}
	getNode := func(name string) *corev1.Node {
		GinkgoHelper()
		n := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, n)).To(Succeed())
		return n
	}
	setCondition := func(name string, bad bool) {
		GinkgoHelper()
		n := getNode(name)
		status := corev1.ConditionFalse
		if bad {
			status = corev1.ConditionTrue
		}
		now := metav1.NewTime(clk.Now())
		c := health.FindCondition(n, cond)
		if c == nil {
			n.Status.Conditions = append(n.Status.Conditions, corev1.NodeCondition{Type: cond})
			c = &n.Status.Conditions[len(n.Status.Conditions)-1]
		}
		if c.Status != status {
			c.LastTransitionTime = now
		}
		c.Status, c.LastHeartbeatTime, c.Reason = status, now, "Test"
		Expect(k8sClient.Status().Update(ctx, n)).To(Succeed())
	}
	annotate := func(name, key, value string) {
		GinkgoHelper()
		n := getNode(name)
		if n.Annotations == nil {
			n.Annotations = map[string]string{}
		}
		n.Annotations[key] = value
		Expect(k8sClient.Update(ctx, n)).To(Succeed())
	}
	// ownTaints returns the taints this operator manages; the API server adds
	// node.kubernetes.io/not-ready to new nodes by itself.
	ownTaints := func(name string) []string {
		GinkgoHelper()
		var keys []string
		for _, t := range getNode(name).Spec.Taints {
			if t.Key == health.TaintProblem || t.Key == health.TaintFailed || t.Key == health.DefaultStartupTaint {
				keys = append(keys, t.Key)
			}
		}
		return keys
	}
	reconcileNode := func(name string) ctrl.Result {
		GinkgoHelper()
		res, err := nodes.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	remFor := func(node string) *v1alpha1.NodeRemediation {
		GinkgoHelper()
		list := &v1alpha1.NodeRemediationList{}
		Expect(k8sClient.List(ctx, list)).To(Succeed())
		var found *v1alpha1.NodeRemediation
		for i := range list.Items {
			if list.Items[i].Spec.NodeName == node {
				Expect(found).To(BeNil(), "more than one remediation for node %s", node)
				found = &list.Items[i]
			}
		}
		return found
	}
	// stepRem reconciles the node's remediation n times and returns its latest state.
	stepRem := func(node string, n int) *v1alpha1.NodeRemediation {
		GinkgoHelper()
		rem := remFor(node)
		Expect(rem).NotTo(BeNil(), "no remediation for node %s", node)
		for range n {
			_, err := rems.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: rem.Name}})
			Expect(err).NotTo(HaveOccurred())
		}
		return remFor(node)
	}
	newPod := func(name, node string, gpu bool) *corev1.Pod {
		GinkgoHelper()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: pool + "-" + name, Namespace: "default", Labels: map[string]string{"app": pool + "-" + name}},
			Spec: corev1.PodSpec{
				NodeName:                      node,
				TerminationGracePeriodSeconds: new(int64(0)),
				Containers:                    []corev1.Container{{Name: "c", Image: "busybox"}},
			},
		}
		if gpu {
			pod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}
		}
		create(pod)
		pod.Status.Phase = corev1.PodRunning
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		return pod
	}
	podExists := func(pod *corev1.Pod) bool {
		GinkgoHelper()
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})
		if apierrors.IsNotFound(err) {
			return false
		}
		Expect(err).NotTo(HaveOccurred())
		return true
	}
	// failNode makes the node bad and runs the node reconciler past the toleration.
	failNode := func(name string) {
		GinkgoHelper()
		setCondition(name, true)
		reconcileNode(name)
		clk.Step(6 * time.Minute)
		reconcileNode(name)
	}

	// --- node health ---

	It("taints a problem node, leaves its pods alone, and untaints once the condition settles", func() {
		newPolicy(nil)
		name := newNode("a")
		pod := newPod("job", name, true)

		setCondition(name, true)
		res := reconcileNode(name)
		Expect(health.HasTaint(getNode(name), health.TaintProblem)).To(BeTrue())
		Expect(res.RequeueAfter).To(BeNumerically("~", 5*time.Minute, time.Second))
		Expect(remFor(name)).To(BeNil())
		Expect(podExists(pod)).To(BeTrue())

		clk.Step(2 * time.Minute)
		setCondition(name, false)
		reconcileNode(name)
		Expect(health.HasTaint(getNode(name), health.TaintProblem)).To(BeTrue(), "must wait for the settle window")

		clk.Step(61 * time.Second)
		reconcileNode(name)
		Expect(health.HasTaint(getNode(name), health.TaintProblem)).To(BeFalse())
		Expect(remFor(name)).To(BeNil())
		Expect(podExists(pod)).To(BeTrue())
	})

	It("starts a remediation only after the toleration window", func() {
		newPolicy(nil)
		name := newNode("a")
		setCondition(name, true)
		clk.Step(4 * time.Minute)
		reconcileNode(name)
		Expect(remFor(name)).To(BeNil())

		clk.Step(2 * time.Minute)
		reconcileNode(name)
		rem := remFor(name)
		Expect(rem).NotTo(BeNil())
		Expect(rem.Spec.ConditionType).To(Equal(cond))
		Expect(rem.Spec.Actions).To(Equal([]v1alpha1.ActionType{v1alpha1.ActionReplace}))

		reconcileNode(name) // a second pass must not duplicate it
		Expect(remFor(name)).NotTo(BeNil())
	})

	It("holds a second remediation back when the disruption cap is reached", func() {
		newPolicy(func(s *v1alpha1.RemediationPolicySpec) { s.MaxUnavailable = new(intstr.FromInt32(1)) })
		a, b := newNode("a"), newNode("b")
		newNode("c")
		failNode(a)
		failNode(b)
		Expect(remFor(a)).NotTo(BeNil())
		Expect(remFor(b)).To(BeNil())
		Expect(health.HasTaint(getNode(b), health.TaintProblem)).To(BeTrue(), "still kept out of scheduling")

		// Once the first node is replaced the second may proceed.
		stepRem(a, 4)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: a}, &corev1.Node{}))).To(BeTrue())
		Expect(stepRem(a, 1).Status.Phase).To(Equal(v1alpha1.PhaseReplaced))
		reconcileNode(b)
		Expect(remFor(b)).NotTo(BeNil())
	})

	It("scales a percentage cap by the governed node count, rounding up", func() {
		newPolicy(func(s *v1alpha1.RemediationPolicySpec) { s.MaxUnavailable = new(intstr.FromString("50%")) })
		a, b, c := newNode("a"), newNode("b"), newNode("c")
		failNode(a)
		failNode(b)
		failNode(c)
		Expect(remFor(a)).NotTo(BeNil())
		Expect(remFor(b)).NotTo(BeNil())
		Expect(remFor(c)).To(BeNil())
	})

	It("changes nothing in dry-run mode and reports the plan in the policy status", func() {
		policy := newPolicy(func(s *v1alpha1.RemediationPolicySpec) {
			s.DryRun = true
			s.MaxUnavailable = new(intstr.FromInt32(1))
			s.Conditions[0].Actions = []v1alpha1.ActionType{v1alpha1.ActionKillPods, v1alpha1.ActionReplace}
		})
		a, b, c := newNode("a"), newNode("b"), newNode("c")
		setCondition(newNode("d"), false)
		pod := newPod("train", a, true)
		setCondition(a, true)
		setCondition(b, true)
		clk.Step(6 * time.Minute) // a and b are past their toleration
		setCondition(c, true)     // c has only just turned bad
		for _, n := range []string{a, b, c} {
			reconcileNode(n)
			Expect(ownTaints(n)).To(BeEmpty(), "dry run must not taint")
			Expect(getNode(n).Spec.Unschedulable).To(BeFalse())
			Expect(remFor(n)).To(BeNil(), "dry run must not start a remediation")
		}
		Expect(podExists(pod)).To(BeTrue())

		policies := &RemediationPolicyReconciler{Client: k8sClient, Clock: clk}
		_, err := policies.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: policy.Name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
		Expect(policy.Status.DryRunDue).To(Equal(int32(2)))
		plan := policy.Status.DryRunPlan
		Expect(plan).To(HaveLen(3))
		Expect([]string{plan[0].Node, plan[1].Node, plan[2].Node}).To(Equal([]string{a, b, c}))
		Expect(plan[0].Due).To(BeTrue())
		Expect(plan[0].BlockedByCap).To(BeFalse())
		Expect(plan[0].Actions).To(Equal([]v1alpha1.ActionType{v1alpha1.ActionKillPods, v1alpha1.ActionReplace}))
		Expect(plan[1].Due).To(BeTrue())
		Expect(plan[1].BlockedByCap).To(BeTrue(), "maxUnavailable: 1 would hold the second node back")
		Expect(plan[2].Due).To(BeFalse())
		Expect(plan[2].RemediateAfter.Time).To(BeTemporally("~", clk.Now().Add(5*time.Minute), time.Second))

		// Turning dry run off makes the same plan real, and clears the report.
		policy.Spec.DryRun = false
		Expect(k8sClient.Update(ctx, policy)).To(Succeed())
		reconcileNode(a)
		Expect(ownTaints(a)).To(ContainElement(health.TaintProblem))
		Expect(remFor(a)).NotTo(BeNil())
		_, err = policies.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: policy.Name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
		Expect(policy.Status.DryRunPlan).To(BeEmpty())
		Expect(policy.Status.Remediating).To(Equal(int32(1)))
	})

	It("treats a node that never reported its conditions as a problem after the grace period", func() {
		newPolicy(func(s *v1alpha1.RemediationPolicySpec) {
			s.MissingConditionGrace = &metav1.Duration{Duration: 3 * time.Minute}
		})
		silent, reporting := newNode("silent"), newNode("reporting")
		setCondition(reporting, false)
		reconcileNode(silent)
		Expect(ownTaints(silent)).To(BeEmpty(), "inside the grace period")

		clk.Step(4 * time.Minute)
		reconcileNode(silent)
		reconcileNode(reporting)
		Expect(ownTaints(silent)).To(ContainElement(health.TaintProblem), "no agent report is not a healthy report")
		Expect(ownTaints(reporting)).To(BeEmpty())
		Expect(remFor(silent)).To(BeNil(), "still inside the toleration")

		clk.Step(6 * time.Minute)
		reconcileNode(silent)
		Expect(remFor(silent)).NotTo(BeNil())

		// The agent starting to report clears it like any other problem.
		late := newNode("late")
		clk.Step(4 * time.Minute)
		reconcileNode(late)
		Expect(ownTaints(late)).To(ContainElement(health.TaintProblem))
		setCondition(late, false)
		clk.Step(2 * time.Minute)
		reconcileNode(late)
		Expect(ownTaints(late)).To(BeEmpty())
	})

	It("pauses a running remediation when the policy is switched to dry run", func() {
		policy := newPolicy(nil)
		name := newNode("a")
		pod := newPod("web", name, false)
		failNode(name)
		Expect(stepRem(name, 1).Status.Phase).To(Equal(v1alpha1.PhaseRunning))

		policy.Spec.DryRun = true
		Expect(k8sClient.Update(ctx, policy)).To(Succeed())
		stepRem(name, 5)
		Expect(podExists(pod)).To(BeTrue(), "no drain while in dry run")
		Expect(getNode(name).Spec.Unschedulable).To(BeFalse())
	})

	It("treats a stale heartbeat as a problem", func() {
		newPolicy(func(s *v1alpha1.RemediationPolicySpec) {
			s.HeartbeatTimeout = &metav1.Duration{Duration: 2 * time.Minute}
		})
		name := newNode("a")
		setCondition(name, false)
		reconcileNode(name)
		Expect(health.HasTaint(getNode(name), health.TaintProblem)).To(BeFalse())

		clk.Step(3 * time.Minute)
		reconcileNode(name)
		Expect(health.HasTaint(getNode(name), health.TaintProblem)).To(BeTrue())

		setCondition(name, false) // the agent is back
		reconcileNode(name)
		Expect(health.HasTaint(getNode(name), health.TaintProblem)).To(BeFalse())
	})

	It("ignores nodes no policy selects", func() {
		newPolicy(nil)
		create(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: pool + "-other"}})
		setCondition(pool+"-other", true)
		clk.Step(time.Hour)
		reconcileNode(pool + "-other")
		Expect(ownTaints(pool + "-other")).To(BeEmpty())
		Expect(remFor(pool + "-other")).To(BeNil())
	})

	// --- startup validation ---

	It("releases a new node only after the conditions exist and two healthy cycles", func() {
		newPolicy(func(s *v1alpha1.RemediationPolicySpec) { s.Startup = &v1alpha1.StartupSpec{} })
		startup := corev1.Taint{Key: health.DefaultStartupTaint, Effect: corev1.TaintEffectNoSchedule}
		name := newNode("a", startup)

		reconcileNode(name)
		Expect(health.HasTaint(getNode(name), health.DefaultStartupTaint)).To(BeTrue(), "no condition reported yet")

		setCondition(name, false)
		annotate(name, health.AnnHealthyCycles, "1")
		reconcileNode(name)
		Expect(health.HasTaint(getNode(name), health.DefaultStartupTaint)).To(BeTrue(), "one cycle is not enough")

		annotate(name, health.AnnHealthyCycles, "2")
		reconcileNode(name)
		Expect(health.HasTaint(getNode(name), health.DefaultStartupTaint)).To(BeFalse())
	})

	It("counts a device's failures before quarantining it when the policy says so", func() {
		newPolicy(func(s *v1alpha1.RemediationPolicySpec) {
			s.Startup = &v1alpha1.StartupSpec{}
			s.QuarantineAfterFailures = new(int32(2))
		})
		uuid := "GPU-" + pool
		dev := &v1alpha1.QuarantinedDevice{
			ObjectMeta: metav1.ObjectMeta{Name: deviceName(uuid)},
			Spec:       v1alpha1.QuarantinedDeviceSpec{UUID: uuid, Reason: "test"},
		}
		create(dev)
		dev.Status.Failures = 1
		Expect(k8sClient.Status().Update(ctx, dev)).To(Succeed())
		taint := corev1.Taint{Key: health.DefaultStartupTaint, Effect: corev1.TaintEffectNoSchedule}
		first := newNode("a", taint)
		setCondition(first, false)
		annotate(first, health.AnnHealthyCycles, "5")
		annotate(first, health.AnnDeviceUUIDs, uuid)
		reconcileNode(first)
		Expect(health.HasTaint(getNode(first), health.DefaultStartupTaint)).To(BeFalse(), "one failure is below the threshold of two")

		dev.Status.Failures = 2
		Expect(k8sClient.Status().Update(ctx, dev)).To(Succeed())
		second := newNode("b", taint)
		setCondition(second, false)
		annotate(second, health.AnnHealthyCycles, "5")
		annotate(second, health.AnnDeviceUUIDs, uuid)
		reconcileNode(second)
		Expect(health.HasTaint(getNode(second), health.DefaultStartupTaint)).To(BeTrue(), "the second failure quarantines the device")
		Expect(k8sClient.Delete(ctx, dev)).To(Succeed())
	})

	It("treats a condition that keeps turning bad as a problem while it reads healthy", func() {
		newPolicy(func(s *v1alpha1.RemediationPolicySpec) { s.Conditions[0].FlapThreshold = 3 })
		name := newNode("a")
		setCondition(name, false)
		stamp := func(ago ...time.Duration) {
			times := make([]string, 0, len(ago))
			for _, d := range ago {
				times = append(times, `"`+clk.Now().Add(-d).UTC().Format(time.RFC3339)+`"`)
			}
			annotate(name, health.AnnTurnedBad, `{"`+cond+`":[`+strings.Join(times, ",")+`]}`)
		}
		stamp(50*time.Minute, 20*time.Minute)
		reconcileNode(name)
		Expect(ownTaints(name)).To(BeEmpty(), "two episodes are below the threshold of three")

		// Three episodes in the hour, each far shorter than the 5m toleration:
		// the node is held, and the toleration runs from the first one.
		stamp(50*time.Minute, 20*time.Minute, 2*time.Minute)
		reconcileNode(name)
		Expect(ownTaints(name)).To(ContainElement(health.TaintProblem))
		Expect(remFor(name)).NotTo(BeNil(), "bad since the first episode, which is past the toleration")

		policy := &v1alpha1.RemediationPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: pool}, policy)).To(Succeed())
		eval := health.Evaluate(getNode(name), policy, clk.Now())
		Expect(eval.Problems).To(HaveLen(1))
		Expect(eval.Problems[0].Reason).To(Equal("Flapping"))

		// Episodes older than the window no longer count.
		Expect(health.Evaluate(getNode(name), policy, clk.Now().Add(45*time.Minute)).Problems).To(BeEmpty())
	})

	It("explains held nodes in the policy status", func() {
		policy := newPolicy(nil)
		healthyNode, bad := newNode("a"), newNode("b")
		setCondition(healthyNode, false)
		setCondition(bad, true)
		reconcileNode(bad)
		policies := &RemediationPolicyReconciler{Client: k8sClient, Clock: clk}
		_, err := policies.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: policy.Name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
		Expect(policy.Status.HeldNodes).To(HaveLen(1), "healthy nodes are not listed")
		held := policy.Status.HeldNodes[0]
		Expect(held.Node).To(Equal(bad))
		Expect(held.State).To(Equal(health.StateProblem))
		Expect(held.Condition).To(Equal(cond))
		Expect(held.Reason).To(Equal("Test"))
		Expect(held.Next).To(ContainSubstring("will start at"))
	})

	It("posts warning events to the webhook once per node and reason", func() {
		var mu sync.Mutex
		var got []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]string
			Expect(json.NewDecoder(r.Body).Decode(&body)).To(Succeed())
			mu.Lock()
			got = append(got, body["text"])
			mu.Unlock()
		}))
		defer srv.Close()
		n := NewNotifier(&events.FakeRecorder{}, srv.URL).(*Notifier)
		now := clk.Now()
		n.Now = func() time.Time { return now }
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-1"}}
		n.Eventf(node, nil, corev1.EventTypeWarning, "ProblemDetected", "Taint", "condition %s is bad", "GPUXidError")
		n.Eventf(node, nil, corev1.EventTypeWarning, "ProblemDetected", "Taint", "condition %s is bad", "GPUXidError")
		n.Eventf(node, nil, corev1.EventTypeNormal, "Recovered", "Untaint", "fine again")
		now = now.Add(11 * time.Minute)
		n.Eventf(node, nil, corev1.EventTypeWarning, "ProblemDetected", "Taint", "condition %s is bad", "GPUXidError")
		n.wg.Wait()
		mu.Lock()
		defer mu.Unlock()
		Expect(got).To(Equal([]string{
			"Mekanik: ProblemDetected on gpu-1: condition GPUXidError is bad",
			"Mekanik: ProblemDetected on gpu-1: condition GPUXidError is bad",
		}), "the repeat within ten minutes and the normal event are not sent")
		Expect(NewNotifier(&events.FakeRecorder{}, "")).To(BeAssignableToTypeOf(&events.FakeRecorder{}))
	})

	It("does not release a node that presents a quarantined device", func() {
		newPolicy(func(s *v1alpha1.RemediationPolicySpec) { s.Startup = &v1alpha1.StartupSpec{} })
		uuid := "GPU-" + pool
		dev := &v1alpha1.QuarantinedDevice{
			ObjectMeta: metav1.ObjectMeta{Name: deviceName(uuid)},
			Spec:       v1alpha1.QuarantinedDeviceSpec{UUID: uuid, Reason: "test"},
		}
		create(dev)
		name := newNode("a", corev1.Taint{Key: health.DefaultStartupTaint, Effect: corev1.TaintEffectNoSchedule})
		setCondition(name, false)
		annotate(name, health.AnnHealthyCycles, "5")
		annotate(name, health.AnnDeviceUUIDs, "GPU-other,"+uuid)
		reconcileNode(name)
		Expect(health.HasTaint(getNode(name), health.DefaultStartupTaint)).To(BeTrue())

		Expect(k8sClient.Delete(ctx, dev)).To(Succeed())
		reconcileNode(name)
		Expect(health.HasTaint(getNode(name), health.DefaultStartupTaint)).To(BeFalse())
	})

	// --- remediation ladder ---

	It("stops the ladder when an in-place action clears the condition", func() {
		newPolicy(func(s *v1alpha1.RemediationPolicySpec) {
			s.Conditions[0].Actions = []v1alpha1.ActionType{v1alpha1.ActionKillPods, v1alpha1.ActionReplace}
		})
		name := newNode("a")
		gpuPod := newPod("train", name, true)
		otherPod := newPod("web", name, false)
		failNode(name)

		rem := stepRem(name, 2)
		Expect(rem.Status.ActionState).To(Equal(v1alpha1.ActionWaiting))
		Expect(podExists(gpuPod)).To(BeFalse(), "the pod holding the GPU is killed")
		Expect(podExists(otherPod)).To(BeTrue(), "other pods are left alone")

		clk.Step(2 * time.Minute)
		setCondition(name, false)
		Expect(stepRem(name, 1).Status.Phase).To(Equal(v1alpha1.PhaseRunning), "must settle first")
		clk.Step(61 * time.Second)
		rem = stepRem(name, 1)
		Expect(rem.Status.Phase).To(Equal(v1alpha1.PhaseRecovered))
		Expect(rem.Status.History).To(HaveLen(1))
		Expect(rem.Status.History[0].Action).To(Equal(v1alpha1.ActionKillPods))

		reconcileNode(name)
		Expect(ownTaints(name)).To(BeEmpty())
		Expect(getNode(name).Spec.Unschedulable).To(BeFalse())
		Expect(podExists(otherPod)).To(BeTrue())
	})

	It("escalates to drain and replace when the condition persists", func() {
		newPolicy(func(s *v1alpha1.RemediationPolicySpec) {
			s.Conditions[0].Actions = []v1alpha1.ActionType{v1alpha1.ActionKillPods, v1alpha1.ActionReplace}
		})
		name := newNode("a")
		otherPod := newPod("web", name, false)
		annotate(name, health.AnnFaultyUUIDs, "GPU-bad-"+pool)
		failNode(name)

		stepRem(name, 2)
		clk.Step(11 * time.Minute) // KillPods did not clear it
		rem := stepRem(name, 2)
		Expect(rem.Status.ActionIndex).To(Equal(int32(1)))
		Expect(rem.Status.ActionState).To(Equal(v1alpha1.ActionDraining))
		Expect(getNode(name).Spec.Unschedulable).To(BeTrue())

		stepRem(name, 2)
		Expect(podExists(otherPod)).To(BeFalse(), "drain evicts the remaining pods")
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: name}, &corev1.Node{}))).To(BeTrue())
		rem = stepRem(name, 1)
		Expect(rem.Status.Phase).To(Equal(v1alpha1.PhaseReplaced))
		Expect(rem.Status.QuarantinedDevices).To(ConsistOf("GPU-bad-" + pool))

		dev := &v1alpha1.QuarantinedDevice{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: deviceName("GPU-bad-" + pool)}, dev)).To(Succeed())
		created = append(created, dev)
		Expect(dev.Status.Failures).To(Equal(int32(1)))
		Expect(dev.Status.LastNode).To(Equal(name))
	})

	It("waits for the agent on ResetGPU and fails the node when the ladder runs out", func() {
		newPolicy(func(s *v1alpha1.RemediationPolicySpec) {
			s.Conditions[0].Actions = []v1alpha1.ActionType{v1alpha1.ActionResetGPU}
		})
		name := newNode("a")
		failNode(name)
		rem := stepRem(name, 2)
		Expect(rem.Status.ActionState).To(Equal(v1alpha1.ActionRequested))

		// The agent reports a successful reset.
		orig := rem.DeepCopy()
		rem.Status.AgentResult = &v1alpha1.AgentActionResult{
			ActionIndex: 0, Action: v1alpha1.ActionResetGPU, Succeeded: true, CompletedAt: metav1.NewTime(clk.Now()),
		}
		Expect(k8sClient.Status().Patch(ctx, rem, client.MergeFrom(orig))).To(Succeed())
		Expect(stepRem(name, 1).Status.ActionState).To(Equal(v1alpha1.ActionWaiting))

		clk.Step(11 * time.Minute) // still bad
		rem = stepRem(name, 1)
		Expect(rem.Status.Phase).To(Equal(v1alpha1.PhaseFailed))
		Expect(rem.Status.History[0].Result).To(Equal("NotCleared"))
		Expect(health.HasTaint(getNode(name), health.TaintFailed)).To(BeTrue())

		reconcileNode(name)
		Expect(remFor(name).Status.Phase).To(Equal(v1alpha1.PhaseFailed), "a failed node is not remediated again")

		// Someone repairs it: the conditions heal and the node comes back by itself.
		setCondition(name, false)
		clk.Step(61 * time.Second)
		reconcileNode(name)
		Expect(ownTaints(name)).To(BeEmpty())
	})

	It("moves on when the agent never answers", func() {
		newPolicy(func(s *v1alpha1.RemediationPolicySpec) {
			s.Conditions[0].Actions = []v1alpha1.ActionType{v1alpha1.ActionResetGPU, v1alpha1.ActionReplace}
		})
		name := newNode("a")
		failNode(name)
		stepRem(name, 2)
		clk.Step(11 * time.Minute)
		rem := stepRem(name, 1)
		Expect(rem.Status.ActionIndex).To(Equal(int32(1)))
		Expect(rem.Status.History[0].Result).To(Equal("AgentTimeout"))
	})

	It("isolates the node for manual repair with strategy None", func() {
		newPolicy(func(s *v1alpha1.RemediationPolicySpec) { s.Replace.Strategy = v1alpha1.ReplaceNone })
		name := newNode("a")
		pod := newPod("web", name, false)
		failNode(name)
		rem := stepRem(name, 4)
		Expect(rem.Status.Phase).To(Equal(v1alpha1.PhaseIsolated))
		Expect(podExists(pod)).To(BeFalse())
		n := getNode(name)
		Expect(n.Spec.Unschedulable).To(BeTrue())
		Expect(health.HasTaint(n, health.TaintFailed)).To(BeTrue())

		// After repair the node is uncordoned, because the operator cordoned it.
		setCondition(name, false)
		clk.Step(61 * time.Second)
		reconcileNode(name)
		Expect(getNode(name).Spec.Unschedulable).To(BeFalse())
		Expect(ownTaints(name)).To(BeEmpty())
	})

	It("respects a PodDisruptionBudget until the drain timeout, then deletes the pod", func() {
		newPolicy(nil)
		name := newNode("a")
		pod := newPod("db", name, false)
		create(&policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{Name: pool, Namespace: "default"},
			Spec: policyv1.PodDisruptionBudgetSpec{
				MaxUnavailable: new(intstr.FromInt32(0)),
				Selector:       &metav1.LabelSelector{MatchLabels: pod.Labels},
			},
		})
		failNode(name)
		rem := stepRem(name, 4)
		Expect(rem.Status.ActionState).To(Equal(v1alpha1.ActionDraining))
		Expect(podExists(pod)).To(BeTrue(), "eviction is blocked by the budget")

		clk.Step(3 * time.Minute)
		stepRem(name, 2)
		Expect(podExists(pod)).To(BeFalse())
		Expect(stepRem(name, 1).Status.Phase).To(Equal(v1alpha1.PhaseReplaced))
	})

	It("kills only the pods on the faulty device when the agent names them", func() {
		newPolicy(func(s *v1alpha1.RemediationPolicySpec) {
			s.Conditions[0].Actions = []v1alpha1.ActionType{v1alpha1.ActionKillPods, v1alpha1.ActionReplace}
		})
		name := newNode("a")
		onFaulty := newPod("on-faulty", name, true)
		onHealthy := newPod("on-healthy", name, true)
		node := getNode(name)
		metav1.SetMetaDataAnnotation(&node.ObjectMeta, health.AnnFaultyPods, `["default/`+onFaulty.Name+`"]`)
		Expect(k8sClient.Update(ctx, node)).To(Succeed())
		failNode(name)

		Expect(stepRem(name, 2).Status.ActionState).To(Equal(v1alpha1.ActionWaiting))
		Expect(podExists(onFaulty)).To(BeFalse(), "the pod on the faulty GPU is killed")
		Expect(podExists(onHealthy)).To(BeTrue(), "a pod on a healthy GPU of the same node is spared")
	})

	It("kills every pod holding a device when the faulty-pods annotation is unreadable", func() {
		newPolicy(func(s *v1alpha1.RemediationPolicySpec) {
			s.Conditions[0].Actions = []v1alpha1.ActionType{v1alpha1.ActionKillPods, v1alpha1.ActionReplace}
		})
		name := newNode("a")
		pod := newPod("train", name, true)
		node := getNode(name)
		metav1.SetMetaDataAnnotation(&node.ObjectMeta, health.AnnFaultyPods, "not json")
		Expect(k8sClient.Update(ctx, node)).To(Succeed())
		failNode(name)

		stepRem(name, 2)
		Expect(podExists(pod)).To(BeFalse())
	})

	It("marks killed pods as disrupted by the platform", func() {
		name := newNode("a")
		pod := newPod("train", name, true)
		pod.Finalizers = []string{"test.mekanik-sh.github.io/hold"}
		Expect(k8sClient.Update(ctx, pod)).To(Succeed())
		killed, err := remediation.KillAcceleratorPods(ctx, k8sClient, k8sClient, name, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(killed).To(Equal(1))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
		Expect(pod.DeletionTimestamp).NotTo(BeNil())
		var found bool
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.DisruptionTarget && c.Reason == remediation.DisruptionReason {
				found = true
			}
		}
		Expect(found).To(BeTrue())
		pod.Finalizers = nil
		Expect(k8sClient.Update(ctx, pod)).To(Succeed())
	})

	It("deletes a finished remediation after the history TTL", func() {
		newPolicy(func(s *v1alpha1.RemediationPolicySpec) { s.HistoryTTL = &metav1.Duration{Duration: time.Hour} })
		name := newNode("a")
		failNode(name)
		Expect(stepRem(name, 5).Status.Phase).To(Equal(v1alpha1.PhaseReplaced))
		clk.Step(2 * time.Hour)
		rem := remFor(name)
		_, err := rems.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: rem.Name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(remFor(name)).To(BeNil())
	})
})
