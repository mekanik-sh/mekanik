//go:build e2e
// +build e2e

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/mekanik-sh/mekanik/test/utils"
)

const (
	namespace    = "mekanik-system"
	problemTaint = "mekanik-sh.github.io/problem"
	poolLabel    = "mekanik-sh.github.io/e2e-pool=workers"
)

const policyYAML = `
apiVersion: mekanik-sh.github.io/v1alpha1
kind: RemediationPolicy
metadata:
  name: e2e
spec:
  nodeSelector:
    matchLabels:
      mekanik-sh.github.io/e2e-pool: workers
  conditions:
  - type: GPUXidError
    tolerationDuration: 30s
    actions: [KillPods, Replace]
  maxUnavailable: 1
  settleDuration: 10s
  actionTimeout: 15s
  drain:
    timeout: 15s
  replace:
    strategy: DeleteNode
`

func kubectl(args ...string) (string, error) {
	return utils.Run(exec.Command("kubectl", args...))
}

func mustKubectl(args ...string) string {
	GinkgoHelper()
	out, err := kubectl(args...)
	Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

func applyYAML(yaml string) {
	GinkgoHelper()
	f := filepath.Join(GinkgoT().TempDir(), "manifest.yaml")
	Expect(os.WriteFile(f, []byte(yaml), 0o600)).To(Succeed())
	mustKubectl("apply", "-f", f)
}

// inject sets what the fake check reports for GPUXidError on a kind node.
func inject(node string, healthy bool) {
	GinkgoHelper()
	script := fmt.Sprintf(
		`mkdir -p /var/lib/mekanik && echo '{"GPUXidError": {"healthy": %t, "message": "injected by e2e"}}' > /var/lib/mekanik/fake.json`,
		healthy)
	_, err := utils.Run(exec.Command("docker", "exec", node, "sh", "-c", script))
	Expect(err).NotTo(HaveOccurred())
}

func taintKeys(node string) string {
	out, _ := kubectl("get", "node", node, "-o", "jsonpath={.spec.taints[*].key}")
	return out
}

func conditionStatus(node, conditionType string) string {
	out, _ := kubectl("get", "node", node, "-o",
		fmt.Sprintf(`jsonpath={.status.conditions[?(@.type=="%s")].status}`, conditionType))
	return strings.TrimSpace(out)
}

// remediations returns "node phase" for every NodeRemediation.
func remediations() []string {
	out, _ := kubectl("get", "noderemediations", "-o",
		`jsonpath={range .items[*]}{.spec.nodeName}{" "}{.status.phase}{"\n"}{end}`)
	return utils.GetNonEmptyLines(out)
}

var _ = Describe("GPU health operator", Ordered, func() {
	var workers []string

	BeforeAll(func() {
		By("deploying the operator with the fake-check agent")
		_, err := utils.Run(exec.Command("make", "deploy-e2e",
			fmt.Sprintf("IMG=%s", managerImage), fmt.Sprintf("AGENT_IMG=%s", agentImage)))
		Expect(err).NotTo(HaveOccurred())
		mustKubectl("-n", namespace, "rollout", "status", "deployment/mekanik-controller-manager", "--timeout=180s")
		mustKubectl("-n", namespace, "rollout", "status", "daemonset/mekanik-agent", "--timeout=180s")

		workers = utils.GetNonEmptyLines(mustKubectl("get", "nodes", "-l", "!node-role.kubernetes.io/control-plane",
			"-o", `jsonpath={range .items[*]}{.metadata.name}{"\n"}{end}`))
		Expect(workers).To(HaveLen(3))
		for _, w := range workers {
			mustKubectl("label", "node", w, poolLabel, "--overwrite")
		}
		applyYAML(policyYAML)
	})

	AfterAll(func() {
		if CurrentSpecReport().Failed() {
			for _, args := range [][]string{
				{"get", "nodes", "-o", "wide"},
				{"get", "noderemediations", "-o", "yaml"},
				{"-n", namespace, "logs", "deployment/mekanik-controller-manager", "--tail=200"},
			} {
				out, _ := kubectl(args...)
				_, _ = fmt.Fprintln(GinkgoWriter, out)
			}
		}
	})

	It("writes the agent's check results as node conditions", func() {
		for _, w := range workers {
			Eventually(func() string { return conditionStatus(w, "GPUXidError") }, time.Minute, 2*time.Second).
				Should(Equal("False"), "node %s", w)
		}
		Eventually(func() string {
			return mustKubectl("get", "remediationpolicy", "e2e", "-o", "jsonpath={.status.healthy}")
		}, time.Minute, 2*time.Second).Should(Equal("3"))
	})

	It("taints a problem node and releases it when the problem clears inside the window", func() {
		node := workers[0]
		applyYAML(fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata:
  name: bystander
  namespace: default
spec:
  nodeName: %s
  terminationGracePeriodSeconds: 0
  containers:
  - name: pause
    image: registry.k8s.io/pause:3.10
`, node))
		mustKubectl("wait", "--for=condition=Ready", "pod/bystander", "--timeout=120s")

		inject(node, false)
		Eventually(func() string { return taintKeys(node) }, time.Minute, time.Second).Should(ContainSubstring(problemTaint))

		inject(node, true)
		Eventually(func() string { return taintKeys(node) }, time.Minute, time.Second).ShouldNot(ContainSubstring(problemTaint))

		Expect(remediations()).To(BeEmpty(), "a problem that clears inside the toleration must not be remediated")
		Expect(mustKubectl("get", "pod", "bystander", "-o", "jsonpath={.status.phase}")).To(Equal("Running"),
			"running pods must be left alone")
	})

	It("remediates persistent failures one node at a time", func() {
		a, b := workers[0], workers[1]
		inject(a, false)
		inject(b, false)

		// Watch until both nodes have been through a remediation, recording the
		// most that were ever running at once.
		maxRunning := 0
		replaced := map[string]bool{}
		Eventually(func() int {
			running := 0
			for _, line := range remediations() {
				fields := strings.Fields(line)
				if len(fields) < 2 {
					running++ // created, phase not yet set
					continue
				}
				switch fields[1] {
				case "Replaced":
					replaced[fields[0]] = true
				case "Running":
					running++
				}
			}
			if running > maxRunning {
				maxRunning = running
			}
			return len(replaced)
		}, 5*time.Minute, time.Second).Should(Equal(2))

		Expect(maxRunning).To(Equal(1), "maxUnavailable: 1 must hold")
		Expect(replaced).To(HaveKey(a))
		Expect(replaced).To(HaveKey(b))

		_, err := kubectl("get", "pod", "bystander")
		Expect(err).To(HaveOccurred(), "the drain must have moved the pod off the node")
		Expect(taintKeys(workers[2])).NotTo(ContainSubstring(problemTaint), "the healthy node is untouched")
		Expect(conditionStatus(workers[2], "GPUXidError")).To(Equal("False"))
	})
})
