<p align="center">
  <img src="docs/banner.svg" alt="Mekanik" width="100%">
</p>

# Mekanik

Mekanik is the mechanic for your GPU nodes: a Kubernetes operator that keeps
unhealthy GPU nodes away from workloads and repairs or replaces them
automatically.

It follows the design Netflix described in
[Reliable GPU compute for large training & inference jobs](https://netflixtechblog.com/reliable-gpu-compute-for-large-training-inference-jobs-d62b03a96d7a)
(October 2026), built as a standalone operator with no dependency on Karpenter,
AWS or NVIDIA, so it runs on any cluster.

> **Status: beta.** The controller and agent are covered by automated tests,
> including an end-to-end run on a kind cluster, and the checks, dry run,
> pod kill, drain and release have run against one real GPU (an RTX 4000 Ada).
> GPU reset and reboot have not run on real hardware. Start with
> `dryRun: true`, and expect the API (`v1alpha1`) to change.
> See [what is and is not verified](#what-is-and-is-not-verified).

## What it does

1. **Detect.** A node agent runs hardware checks every 30 seconds and writes
   the results as node conditions. Checks fail closed: an error, a timeout, a
   hung tool or a missing dependency marks the node unhealthy.
2. **Hold.** A bad condition first taints the node (`mekanik-sh.github.io/problem`,
   `NoSchedule`). New pods stay away; running pods are left alone, because many
   problems clear on their own.
3. **Escalate.** If the condition outlasts its toleration window, the
   controller walks a ladder of actions, cheapest first: kill the pods holding
   the device, reset the GPU, reboot, then drain and replace. It stops as soon
   as the condition clears.
4. **Cap.** `maxUnavailable` limits how many nodes are under remediation at
   once, so a bad check rollout cannot take down the cluster.
5. **Validate new nodes.** Nodes that register with a startup taint are
   released only after the checks have passed twice.
6. **Remember bad devices.** GPUs blamed for a replacement are recorded by
   hardware UUID. A node that shows up with a quarantined GPU is not released.

## Components

| Piece | What it is |
|---|---|
| `RemediationPolicy` | Your configuration: which nodes, which conditions, how long to tolerate each, which actions, the disruption cap. |
| `NodeRemediation` | Created by the controller, one per incident. Records each action and its result. `kubectl get noderemediations`. |
| `QuarantinedDevice` | One per device UUID that caused a replacement. Delete it to clear the quarantine. |
| Manager (`cmd/main.go`) | The controllers. One Deployment. |
| Agent (`cmd/agent`) | DaemonSet on accelerator nodes. Runs checks, writes conditions, carries out GPU reset and reboot. |

The controllers act only on node conditions. You can use
[node-problem-detector](https://github.com/kubernetes/node-problem-detector) or
any other tool in place of the agent: list its condition types in the policy
and set `startup.requiredHealthyCycles: 0`.

## Install

Needs Kubernetes 1.32 or newer and kubectl pointed at the target cluster.

```sh
kubectl apply -f https://github.com/mekanik-sh/mekanik/releases/latest/download/install.yaml
```

That installs the CRDs, the controller, and the agent (on nodes labelled
`nvidia.com/gpu.present=true`) into the `mekanik-system` namespace. Nothing
happens to any node until a policy exists. Add the sample one, which starts in
dry run:

```sh
kubectl apply -f https://github.com/mekanik-sh/mekanik/releases/latest/download/policy.yaml
kubectl get remediationpolicies
```

Check what it would do (see [Dry run](#dry-run)), then set `dryRun: false`.

To fit it to your cluster, download `install.yaml` and edit before applying:

- the agent DaemonSet's `nodeSelector`, if your GPU nodes carry another label;
- the `mekanik-agent-config` ConfigMap: the checks, `expectedCount`, and how
  to reach `nvidia-smi`.

To uninstall, `kubectl delete` the same two files, policy first.

## Policy

See [the sample](config/samples/mekanik_v1alpha1_remediationpolicy.yaml) for
every field with comments. The main ones:

| Field | Meaning | Default |
|---|---|---|
| `conditions[].type` | Node condition to act on. Bad when status is `True` or `Unknown`. | |
| `conditions[].tolerationDuration` | How long it may stay bad before remediation. Short for fatal errors, long for flaky signals. | `5m` |
| `conditions[].actions` | Ordered ladder from `KillPods`, `ResetGPU`, `Reboot`, `Replace`. | `[Replace]` |
| `conditions[].flapThreshold`, `flapWindow` | Turning bad this many times within the window counts as bad since the first time. | off, `1h` |
| `maxUnavailable` | Cap on nodes under remediation or failed, count or percent (rounded up). | `1` |
| `settleDuration` | How long all conditions must stay healthy before the node is trusted again. | `1m` |
| `actionTimeout` | How long each action gets to clear the condition. | `10m` |
| `heartbeatTimeout` | A condition not refreshed for this long counts as bad. | off |
| `missingConditionGrace` | A listed condition the node has never reported counts as bad after this long, so a node whose agent never started is not taken for healthy. `0s` turns it off. | `5m` |
| `quarantineAfterFailures` | Remediations ending in `Replace` because of a device before it is quarantined. | `1` |
| `drain.timeout`, `drain.overridePDBs` | Evictions respect PodDisruptionBudgets for `timeout`, then pods are deleted directly. | `2m`, `true` |
| `replace.strategy` | What `Replace` does after draining (below). | `None` |
| `startup` | Enables startup validation. | off |

A node is governed by the first policy, by name, whose selector matches it.

### Dry run

With `dryRun: true` the operator changes nothing. It adds and removes no
taints, touches no pods, and starts no remediation; one already running is
paused. Instead it shows what it would do:

```sh
kubectl get remediationpolicies
kubectl get remediationpolicy gpu-nodes -o yaml
```

```yaml
status:
  dryRunDue: 2
  dryRunPlan:
  - node: gpu-node-7
    condition: GPUXidError
    reason: FatalXid
    since: "2026-12-14T09:00:00Z"
    remediateAfter: "2026-12-14T09:01:00Z"
    due: true
    actions: [KillPods, ResetGPU, Replace]
  - node: gpu-node-9
    condition: GPUXidError
    since: "2026-12-14T09:00:10Z"
    remediateAfter: "2026-12-14T09:01:10Z"
    due: true
    blockedByCap: true
    actions: [KillPods, ResetGPU, Replace]
```

- `since`: when the condition turned bad; the node would be tainted from then.
- `due`: the toleration has run out, so remediation would be running now.
- `blockedByCap`: due, but `maxUnavailable` would make it wait.
- The `WouldRemediate` column of `kubectl get remediationpolicies` counts the due nodes.

The same information appears as `DryRun` events on each node
(`kubectl describe node <name>`). When the plan looks right, set
`dryRun: false` and the operator starts acting on it.

Startup taints are not removed in dry run either, so do not combine dry run
with nodes that register with the startup taint unless you intend them to wait.

### Why is this node held

The policy status lists every governed node that is not healthy, with what
the check reported and what happens next:

```sh
kubectl get remediationpolicy gpu-nodes -o yaml
```

```yaml
status:
  heldNodes:
  - node: gpu-node-7
    state: problem
    condition: GPUThermal
    reason: GPUTooHot
    message: GPU GPU-23951615 is at 94C (limit 90C)
    since: "2026-12-17T09:00:00Z"
    next: held; remediation (KillPods, Replace) will start at 2026-12-17T09:15:00Z if it has not cleared
```

### Conditions that come and go

A fault that lasts two minutes and returns every ten never outlives a
five-minute toleration, so on its own it is never dealt with. With
`flapThreshold` on a condition, turning bad that many times within
`flapWindow` (default 1h) counts as bad since the first of those times, even
while the condition reads healthy. It relies on the Mekanik agent, which
records when each condition turned bad.

```yaml
conditions:
- type: GPUThermal
  tolerationDuration: 15m
  flapThreshold: 3
```

### Alerts

Set `MEKANIK_WEBHOOK_URL` on the controller to have every warning event
(node held, remediation started, each action, isolated) posted there as
`{"text": "..."}`, the body Slack, Mattermost and Teams workflows accept. The
same reason on the same node is sent at most once in ten minutes. The
controller Deployment in `install.yaml` has the lines to uncomment.

### Which pods KillPods deletes

`KillPods` deletes pods that hold a device (an extended resource such as
`nvidia.com/gpu`, or a DRA claim). When the agent can blame specific GPUs and
the kubelet can say which pod holds which GPU, only the pods on those GPUs are
deleted, and pods on the node's healthy GPUs keep running. The agent reads
this from the kubelet's pod-resources socket and publishes it in the node
annotation `mekanik-sh.github.io/faulty-device-pods`.

It deletes every pod on the node that holds a device when no GPU is blamed
(for example a node-wide fault), when the kubelet cannot be asked, or when
`podResourcesSocket: "off"` is set in the agent ConfigMap. Pods with a DRA
claim, and pods on a device that cannot be matched to a GPU such as a MIG
slice, are always deleted: sparing a pod that was on the faulty GPU is worse
than deleting one that was not.

### Replace strategies

| Strategy | Effect | Use when |
|---|---|---|
| `None` | Node stays drained, cordoned and tainted `mekanik-sh.github.io/failed`. It is released automatically once its conditions heal. | Bare metal, or any cluster where a person repairs hardware. |
| `DeleteNode` | Deletes the Node object. | Something else reaps machines whose Node is gone. On its own the kubelet simply re-registers. |
| `Karpenter` | Deletes the node's `NodeClaim`; Karpenter terminates the instance and provisions a new one. | Karpenter clusters. |
| `ClusterAPI` | Deletes the `Machine` named in the node's annotations. | Self-managed Cluster API clusters, where Machines live in the same cluster. With a separate management cluster, point a `MachineHealthCheck` at the node conditions instead. |

### Startup validation

Startup validation is on when the policy has a `startup` section.
New nodes must register with the startup taint; the controller cannot add it
without a race against the scheduler.

- kubelet: `--register-with-taints=mekanik-sh.github.io/unvalidated=true:NoSchedule`
- Karpenter: `startupTaints` on the NodePool
- Managed node groups: the node group's taint setting

The taint is removed when every condition in the policy has been reported
healthy, the agent has completed `requiredHealthyCycles` consecutive healthy
cycles, and no device on the node is quarantined.

The controller tolerates Mekanik's own taints, so it can run in a cluster
where every node starts out tainted. A startup taint under another
`taintKey` needs a matching toleration on the controller Deployment.

### Quarantined devices

When a node goes through `Replace`, the GPUs blamed for the fault are recorded
by UUID:

```sh
kubectl get quarantineddevices
```

With `quarantineAfterFailures: 2` (default 1) the first such remediation is
only recorded, and the card is quarantined from the second. Use it where a
first failure is often not the card's fault.

A node that presents a quarantined GPU keeps its startup taint, so a faulty
card cannot rejoin the pool in a new node. The record is never removed
automatically, also not when the node heals. Once the card is repaired, or
the fault turned out not to be the card's, delete the record:

```sh
kubectl delete quarantineddevice <name>
```

### Retrying killed pods without blaming the application

Pods the operator kills or force-drains get a `DisruptionTarget` condition
with reason `MekanikRemediation`. A Job can retry them without counting the
failure:

```yaml
podFailurePolicy:
  rules:
  - action: Ignore
    onPodConditions:
    - type: DisruptionTarget
```

## Agent checks

Configured in the agent ConfigMap. Each check has a `timeout` (default 20s).

| Type | Conditions written | What it looks at |
|---|---|---|
| `nvidia-smi` | `GPUMissing`, `GPUMemoryError`, `GPUThermal`, `GPUDegraded` | GPU count, unreadable devices, uncorrectable ECC errors, pending page retirement (up to V100), row remapping pending or failed (A100, H100 and later), temperature. `GPUDegraded` marks a GPU that works but slowly: a PCIe link with fewer lanes than the card supports, or the driver slowing it for a hardware reason. |
| `xid` | `GPUXidError` | Fatal Xid and SXid codes read from `/dev/kmsg`, so they are seen even when the driver tooling hangs. A fatal code stays on its GPU until the agent resets that GPU or the node reboots. The fatal list is yours to tune, with per-model overrides. |
| `network` | `NetworkAdapterDegraded` (configurable) | Count of interfaces up and RDMA ports active (EFA, InfiniBand, RoCE). |
| `metrics` | per rule | Thresholds on a Prometheus endpoint such as dcgm-exporter. |
| `gpu-test` | `GPUComputeError` | Known-answer test: each GPU computes values the CPU can also work out, and a GPU that returns a different one is blamed. Off by default (below). |
| `exec` | configurable | Any command; exit 0 is healthy. Use this for other vendors' accelerators or site-specific tests. |
| `fake` | configurable | Reads results from a JSON file. For tests. |

GPU reset and reboot commands are also set in the ConfigMap. Reboot is
disabled until you give it a command. The reset command names the GPUs to
reset through `{devices}`: the ones the checks blame, or all of them when
none is blamed.

Things to set for your own nodes:

- **`expectedCount`** on the `nvidia-smi` check, when every node in the pool
  has the same number of GPUs. Without it the agent only remembers the most
  GPUs each node has shown, so a node that was already one short when the
  agent first ran is not caught.
- **The policy's conditions must match the checks you run.** A condition the
  policy lists but no check writes makes every node a problem after
  `missingConditionGrace`.
- **`metrics` rules** only for metrics your GPUs export. A missing metric
  fails its rule; the row-remap metric does not exist on V100 and older.

### Known-answer test

A GPU can return wrong results without reporting any error: no Xid, no ECC
count, nothing in `nvidia-smi`. The job trains on garbage or fails later with
a NaN, and nothing points at the card. The `gpu-test` check looks for this
directly. Each GPU computes four million 64-bit values that depend only on
their position and a seed; the agent computes the same values on the CPU and
compares all of them. One wrong bit sets `GPUComputeError` on the node and
names the GPU:

```
GPUComputeError=True  WrongResult: known-answer test at 2026-12-17T10:00:00Z:
  GPU-23951615-...: 1 of 4194304 values are wrong; first at index 2097152:
  got 0xf2e00d171334c2e6, want 0xf2e00d171336c2e6
```

It runs when the agent starts, so it is part of startup validation, and then
every hour (`every`). A run takes 32 MiB of GPU memory for well under a
second. A GPU that would be left with less than 256 MiB free is skipped and
tried again five minutes later; the condition's message says so, and a
skipped GPU is not treated as faulty.

To turn it on, uncomment the `gpu-test` check in the `mekanik-agent-config`
ConfigMap and add a rule to the policy:

```yaml
conditions:
- type: GPUComputeError
  tolerationDuration: 0s
  actions: [KillPods, Replace]
```

The test program is in the agent image and talks to the driver's own
`libcuda.so.1`, so the node needs the NVIDIA driver and nothing else: no CUDA
toolkit and no extra container. It can also be run by hand on any machine
with the driver; `--inject-fault` flips one bit of the result to show that a
wrong answer is caught.

What it does not do: it exercises the GPU's compute path and 32 MiB of its
memory, not all of its memory, so it is not a memory scan, and a fault that
appears only under sustained load or heat can pass a one-second test.

### Burn-in for new servers

The same test program has a burn-in mode for accepting hardware before it
takes work, for example a new or repaired server before it joins a cluster. It needs only the NVIDIA driver on the machine, not
Kubernetes:

```sh
docker create --name mekanik-agent ghcr.io/mekanik-sh/mekanik-agent:v0.6.0
docker cp mekanik-agent:/gputest ./gputest && docker rm mekanik-agent
./gputest --duration 1h
```

Every GPU in the machine is loaded at the same time for the duration. Each
pass computes new values twice, into two different areas of GPU memory,
compares the two results in full, and checks a sample against the CPU. By
default it tests four fifths of each GPU's free memory.

```
Mekanik GPU burn-in   started 2026-12-18T15:33:02Z   ran 21s

GPU 0   NVIDIA RTX 4000 SFF Ada Generation   GPU-23951615-9d0a-588f-185b-800ca7083fe8
  verdict         PASS
  passes          9
  memory tested   1024 MiB
  values          603979776 computed twice and compared, 237420 of them checked against the CPU
  wrong values    0
  temperature     41C at start, 50C at peak
  speed           927 ms per computation early, 924 ms late (+0%)
  GPU busy        78% of the run

Result: PASS
```

The exit status is 0 when every GPU passed, 1 when one returned a wrong value
or failed, 2 when the test could not run. `--json` prints the report for a
machine, `--memory-mib` and `--launch` limit how much memory and GPU time it
takes when the GPU is shared, and `--inject-fault` corrupts one value to show
what a failure looks like.

How to read it: a transient fault (a bit that flips under heat or load) shows
as the two results differing, and is caught wherever it happens. A GPU that
computes the same wrong value both times is caught only where the CPU checks,
which is a sample, on the reasoning that such a fault is not limited to a few
values. "Speed" rising through the run means the GPU slowed as it warmed up.
The output above is a 20-second run on a single healthy card; no burn-in has
yet been run for hours, on a multi-GPU server, or on a card that fails.

### Testing a server without Kubernetes

`mekanik check` runs the hardware checks and the burn-in together on any Linux
server with the NVIDIA driver, and writes one PASS, FAIL or INCOMPLETE report.
It never resets a GPU or stops a job, but it puts every GPU under heavy load, so
do not run it next to other work.

```sh
CGO_ENABLED=0 go build -o . ./cmd/mekanik ./cmd/gputest
sudo ./mekanik check --expect-gpus 8 --burn-in 1h --report report.html
```

A check that could not run makes the result INCOMPLETE, never PASS, and so
does a burn-in that covered less than half of a GPU's memory. So far it has run
on one real GPU (RTX 4000 SFF Ada): a 10-minute burn-in over 15 GiB passed with
no false alarm. The GPU computes for about half of a burn-in and waits while the
results are checked. Several GPUs and a really faulty GPU are still to be tried.

### What a healthy condition was based on

A GPU that cannot report a signal is not the same as a GPU that is fine. The
message of each healthy condition says what was actually looked at:

```
GPUMemoryError=False  checked row remapping; not reported by the GPUs: ECC errors, page retirement
GPUDegraded=False     checked PCIe link width, hardware slowdown
```

`not checked: ...` means the GPUs report none of the signals behind that
condition, so it can never turn bad on this hardware.

### Using DCGM

If the nodes already run dcgm-exporter (it comes with the NVIDIA GPU
Operator), the `metrics` check can read it in addition to, or instead of,
`nvidia-smi`:

```yaml
- name: dcgm
  type: metrics
  url: http://127.0.0.1:9400/metrics
  rules:
  - {metric: DCGM_FI_DEV_GPU_TEMP, condition: GPUThermal, max: 90}
  - {metric: DCGM_FI_DEV_ROW_REMAP_FAILURE, condition: GPUMemoryError, max: 0}
```

The agent uses the host network, so `127.0.0.1` reaches an exporter that
listens on the node. If the exporter is down the check fails closed, like
every other check.

### Agent permissions

The agent runs privileged on the node. In the cluster it may only change its
own node and report on remediations for its own node: a
ValidatingAdmissionPolicy compares each request with the node the agent's
token is bound to. That needs Kubernetes 1.32 or newer; on older clusters
remove `admission_policy.yaml` from `config/agent/kustomization.yaml`, and an
agent can then write to any node.

## Observability

Every transition is a Kubernetes event on the node. Prometheus metrics from
the manager:

- `mekanik_nodes{policy,state}`: nodes that are `healthy`, `problem`, `remediating`, `failed`, `unvalidated`. `healthy / sum` is the schedulable share.
- `mekanik_remediations_total{policy,phase}`: finished remediations by outcome.
- `mekanik_remediation_actions_total{action,result}`: which actions fail to clear problems.
- `mekanik_remediation_duration_seconds{phase}`: time to recover or replace.

`kubectl get remediationpolicies` shows the same counts per policy.

## Development

```sh
make test        # unit and envtest suites
make test-e2e    # builds images, creates a 4-node kind cluster, runs the full loop, deletes the cluster
make run         # run the manager locally against the current kube context
```

`make test-e2e` uses its own kubeconfig (`bin/e2e-kubeconfig`), so your
current kubectl context is not changed.

## What is and is not verified

Covered by automated tests: the controller logic (taint and release,
toleration window, disruption cap, action ladder, drain with
PodDisruptionBudgets, startup validation, quarantine), the agent's
fail-closed runner, and each check against recorded output. An end-to-end
test runs the whole loop on a kind cluster.

Run on real hardware, once, on a single NVIDIA RTX 4000 SFF Ada (driver 550)
with v0.2.0:

- the `nvidia-smi` check, including the row-remapping query, and the kernel
  log check reporting a healthy GPU with no false alarm;
- an over-temperature fault from the card's real temperature, and a missing
  GPU from `expectedCount`;
- dry run, `KillPods`, drain, isolation with strategy `None`, quarantine of
  the card's UUID, startup validation and automatic release.

With v0.4.0 and later on the same card: the slow-GPU check, the coverage
messages and the held-node status; and the known-answer test, which returned
the right answer for every value, caught an injected one-bit fault, and
skipped cleanly when told to leave more memory free than the card had. The
card is healthy, so the test has never seen a real wrong answer.

[hack/real-gpu-test.md](hack/real-gpu-test.md) describes how to repeat this
on one machine without disturbing other work on it.

Not yet run against real hardware: a real Xid from a failing GPU, the
network check on EFA or InfiniBand, GPU reset, reboot, more than one GPU per
node, `KillPods` limited to the faulty GPU's pods with the NVIDIA device
plugin, and the Karpenter and Cluster API replace strategies against real
installations. Run with `dryRun: true` on a real cluster first.

## Mekanik or NVSentinel

[NVSentinel](https://github.com/NVIDIA/NVSentinel) is NVIDIA's open-source
GPU fault detection and remediation system for Kubernetes. It is far more
proven (NVIDIA runs it on clusters with tens of thousands of GPUs), detects
more through DCGM and cloud maintenance events, and has finer drain policies.
It needs the NVIDIA GPU Operator with DCGM and, by default,
cert-manager and a database. For a large NVIDIA fleet that already runs the
GPU Operator, use NVSentinel.

Mekanik is for the other end: small clusters, bare metal and labs that want
GPU node repair without that stack. It is one manifest with two components,
needs only `nvidia-smi` on the node, waits a per-fault tolerance window before
acting, limits how many nodes are under repair at once without a breaker to
reset by hand, shows a dry-run plan before it changes anything, and can test
that each GPU still computes correctly rather than only read its error counters.

## Not included

Job-level pieces of the Netflix design are outside a node operator's scope:
checkpointing and elastic workers, slow-rank detection, MIG repartitioning,
DRA-based placement, and the sched_ext scheduler.

## License

Mekanik is licensed under the [Apache License 2.0](LICENSE).
