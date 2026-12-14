package agent

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/Deepak-du/mekanik/api/v1alpha1"
	"github.com/Deepak-du/mekanik/internal/health"
)

// Reporter writes check results to the agent's Node and runs requested actions.
type Reporter struct {
	Client   client.Client
	NodeName string
	Actions  ActionsConfig
	Now      func() time.Time
	// Exec runs an action command; replaceable in tests.
	Exec func(ctx context.Context, argv []string) (string, error)

	healthyCycles int
}

// Publish writes the report as node conditions and annotations.
func (r *Reporter) Publish(ctx context.Context, report Report) error {
	node := &corev1.Node{}
	if err := r.Client.Get(ctx, types.NamespacedName{Name: r.NodeName}, node); err != nil {
		return err
	}
	now := metav1.NewTime(r.Now())

	// Conditions go through a strategic merge patch, which merges the list by
	// type and so leaves the kubelet's own conditions untouched.
	orig := node.DeepCopy()
	for _, res := range report.Results {
		status := corev1.ConditionTrue
		if res.Healthy {
			status = corev1.ConditionFalse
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
			ok, msg := r.run(ctx, r.Actions.ResetGPU, "resetGPU")
			err = r.report(ctx, rem, action, ok, msg)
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
