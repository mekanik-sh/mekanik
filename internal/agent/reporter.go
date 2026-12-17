package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/mekanik-sh/mekanik/api/v1alpha1"
	"github.com/mekanik-sh/mekanik/internal/health"
)

// Reporter writes check results to the agent's Node and runs requested actions.
type Reporter struct {
	Client   client.Client
	NodeName string
	Actions  ActionsConfig
	Now      func() time.Time
	// Exec runs an action command; replaceable in tests.
	Exec func(ctx context.Context, argv []string) (string, error)
	// OnReset is told which devices a successful ResetGPU reset; nil means all.
	OnReset func(at time.Time, uuids []string)
	// PodDevices lists the devices each pod on the node holds; nil when unknown.
	PodDevices func(ctx context.Context) ([]PodDevice, error)

	healthyCycles int
	devices       []string
	faulty        []string
}

const devicesPlaceholder = "{devices}"

// resetCommand fills in the devices to reset. It returns the command, the
// devices it names (nil when it resets them all), and why it cannot run.
func (r *Reporter) resetCommand() ([]string, []string, string) {
	targeted := false
	for _, arg := range r.Actions.ResetGPU {
		targeted = targeted || strings.Contains(arg, devicesPlaceholder)
	}
	if !targeted {
		return r.Actions.ResetGPU, nil, ""
	}
	targets := r.faulty
	if len(targets) == 0 {
		targets = r.devices
	}
	if len(targets) == 0 {
		return nil, nil, "no device is visible to reset"
	}
	argv := make([]string, len(r.Actions.ResetGPU))
	for i, arg := range r.Actions.ResetGPU {
		argv[i] = strings.ReplaceAll(arg, devicesPlaceholder, strings.Join(targets, ","))
	}
	return argv, append([]string{}, targets...), ""
}

// Publish writes the report as node conditions and annotations.
func (r *Reporter) Publish(ctx context.Context, report Report) error {
	r.devices, r.faulty = report.Devices, report.Faulty
	node := &corev1.Node{}
	if err := r.Client.Get(ctx, types.NamespacedName{Name: r.NodeName}, node); err != nil {
		return err
	}
	now := metav1.NewTime(r.Now())

	// Conditions go through a strategic merge patch, which merges the list by
	// type and so leaves the kubelet's own conditions untouched.
	orig := node.DeepCopy()
	turnedBad := health.TurnedBad(node)
	for _, res := range report.Results {
		status := corev1.ConditionTrue
		if res.Healthy {
			status = corev1.ConditionFalse
		}
		if existing := health.FindCondition(node, res.Condition); !res.Healthy && (existing == nil || existing.Status != status) {
			turnedBad[res.Condition] = append(turnedBad[res.Condition], now.Time.UTC())
		}
		cond := corev1.NodeCondition{
			Type: corev1.NodeConditionType(res.Condition), Status: status,
			Reason: res.Reason, Message: truncate(res.Message, 1024),
			LastHeartbeatTime: now, LastTransitionTime: now,
		}
		if existing := health.FindCondition(node, res.Condition); existing != nil {
			if existing.Status == status {
				cond.LastTransitionTime = existing.LastTransitionTime
			}
			*existing = cond
		} else {
			node.Status.Conditions = append(node.Status.Conditions, cond)
		}
	}
	if err := r.Client.Status().Patch(ctx, node, client.StrategicMergeFrom(orig)); err != nil {
		return fmt.Errorf("patching node conditions: %w", err)
	}

	if report.AllHealthy() {
		if r.healthyCycles < health.MaxHealthyCycles {
			r.healthyCycles++
		}
	} else {
		r.healthyCycles = 0
	}
	want := map[string]string{
		health.AnnHealthyCycles: strconv.Itoa(r.healthyCycles),
		health.AnnDeviceUUIDs:   health.JoinList(report.Devices),
		health.AnnFaultyUUIDs:   health.JoinList(report.Faulty),
		health.AnnFaultyPods:    r.faultyPods(ctx, report),
		health.AnnTurnedBad:     encodeTurnedBad(turnedBad, now.Time),
	}
	orig = node.DeepCopy()
	changed := false
	for key, value := range want {
		if node.Annotations[key] == value {
			continue
		}
		changed = true
		if value == "" {
			delete(node.Annotations, key)
			continue
		}
		if node.Annotations == nil {
			node.Annotations = map[string]string{}
		}
		node.Annotations[key] = value
	}
	if !changed {
		return nil
	}
	if err := r.Client.Patch(ctx, node, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("patching node annotations: %w", err)
	}
	return nil
}

// encodeTurnedBad drops what is too old to matter and keeps the newest few
// times per condition, so the annotation stays small.
func encodeTurnedBad(all map[string][]time.Time, now time.Time) string {
	kept := map[string][]time.Time{}
	for condition, times := range all {
		var recent []time.Time
		for _, at := range times {
			if now.Sub(at) <= health.TurnedBadFor {
				recent = append(recent, at.UTC().Truncate(time.Second))
			}
		}
		if len(recent) > health.TurnedBadKept {
			recent = recent[len(recent)-health.TurnedBadKept:]
		}
		if len(recent) > 0 {
			kept[condition] = recent
		}
	}
	if len(kept) == 0 {
		return ""
	}
	out, err := json.Marshal(kept)
	if err != nil {
		return ""
	}
	return string(out)
}

// faultyPods is the value of the faulty-pods annotation: a JSON list while a
// device is blamed and the kubelet can say who holds it, otherwise empty so
// that the annotation is removed and the controller assumes every pod.
func (r *Reporter) faultyPods(ctx context.Context, report Report) string {
	if len(report.Faulty) == 0 || r.PodDevices == nil {
		return ""
	}
	held, err := r.PodDevices(ctx)
	if err != nil {
		return ""
	}
	pods := PodsOnFaultyDevices(held, report.Devices, report.Faulty)
	if pods == nil {
		pods = []string{}
	}
	out, err := json.Marshal(pods)
	if err != nil {
		return ""
	}
	return string(out)
}

// HandleActions runs the node-local action of any NodeRemediation that is
// waiting on this node's agent, and reports the result.
func (r *Reporter) HandleActions(ctx context.Context) error {
	rems := &v1alpha1.NodeRemediationList{}
	if err := r.Client.List(ctx, rems); err != nil {
		return err
	}
	for i := range rems.Items {
		rem := &rems.Items[i]
		st := rem.Status
		action := rem.CurrentAction()
		if rem.Spec.NodeName != r.NodeName || st.Phase != v1alpha1.PhaseRunning || st.ActionState != v1alpha1.ActionRequested {
			continue
		}
		if st.AgentResult != nil && st.AgentResult.ActionIndex == st.ActionIndex && st.AgentResult.Action == action {
			continue // already done
		}
		var err error
		switch action {
		case v1alpha1.ActionResetGPU:
			argv, targets, blocked := r.resetCommand()
			ok, msg := false, blocked
			if blocked == "" {
				if ok, msg = r.run(ctx, argv, "resetGPU"); ok && r.OnReset != nil {
					r.OnReset(r.Now(), targets)
				}
				if len(targets) > 0 {
					msg = strings.TrimSpace("reset " + strings.Join(targets, ",") + ": " + msg)
				}
			}
			err = r.report(ctx, rem, action, ok, truncate(msg, 1024))
		case v1alpha1.ActionReboot:
			if len(r.Actions.Reboot) == 0 {
				err = r.report(ctx, rem, action, false, "reboot is not enabled in the agent configuration")
				break
			}
			// Report first: once the reboot starts there is no chance to.
			if err = r.report(ctx, rem, action, true, "reboot triggered"); err == nil {
				if ok, msg := r.run(ctx, r.Actions.Reboot, "reboot"); !ok {
					err = r.report(ctx, rem, action, false, msg)
				}
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *Reporter) run(ctx context.Context, argv []string, name string) (bool, string) {
	if len(argv) == 0 {
		return false, name + " is not enabled in the agent configuration"
	}
	cctx, cancel := context.WithTimeout(ctx, r.Actions.Timeout.Duration)
	defer cancel()
	run := r.Exec
	if run == nil {
		run = func(ctx context.Context, argv []string) (string, error) {
			cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
			cmd.WaitDelay = 2 * time.Second
			out, err := cmd.CombinedOutput()
			return string(out), err
		}
	}
	out, err := run(cctx, argv)
	out = truncate(strings.TrimSpace(out), 1024)
	if err != nil {
		return false, strings.TrimSpace(err.Error() + ": " + out)
	}
	return true, out
}

func (r *Reporter) report(ctx context.Context, rem *v1alpha1.NodeRemediation, action v1alpha1.ActionType, ok bool, msg string) error {
	orig := rem.DeepCopy()
	rem.Status.AgentResult = &v1alpha1.AgentActionResult{
		ActionIndex: rem.Status.ActionIndex, Action: action, Succeeded: ok, Message: msg,
		CompletedAt: metav1.NewTime(r.Now()),
	}
	return r.Client.Status().Patch(ctx, rem, client.MergeFrom(orig))
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
