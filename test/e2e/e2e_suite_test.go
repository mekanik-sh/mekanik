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
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/mekanik-sh/mekanik/test/utils"
)

const (
	managerImage = "example.com/mekanik:e2e"
	agentImage   = "example.com/mekanik-agent:e2e"
)

// TestE2E runs the end-to-end suite against a kind cluster with three workers.
// The agent runs its fake check, so no GPU is needed.
func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "e2e suite")
}

var _ = BeforeSuite(func() {
	// Never run against anything but this suite's own kind cluster.
	cluster := os.Getenv("KIND_CLUSTER")
	if cluster == "" {
		cluster = "mekanik-test-e2e"
	}
	current, err := utils.Run(exec.Command("kubectl", "config", "current-context"))
	Expect(err).NotTo(HaveOccurred(), "No kubectl context; run the suite with 'make test-e2e'")
	Expect(strings.TrimSpace(current)).To(Equal("kind-"+cluster),
		"Refusing to run: the kubectl context is not this suite's kind cluster. Use 'make test-e2e'")

	By("building the manager and agent images")
	_, err = utils.Run(exec.Command("make", "docker-build",
		fmt.Sprintf("IMG=%s", managerImage), fmt.Sprintf("AGENT_IMG=%s", agentImage)))
	Expect(err).NotTo(HaveOccurred(), "Failed to build the images")

	By("loading the images into kind")
	for _, image := range []string{managerImage, agentImage} {
		Expect(utils.LoadImageToKindClusterWithName(image)).To(Succeed(), "Failed to load %s into kind", image)
	}
})
