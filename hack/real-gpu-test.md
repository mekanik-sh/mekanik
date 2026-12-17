# Testing Mekanik on one real GPU machine

How to run Mekanik against a real NVIDIA GPU on a single Linux machine that
is busy with other work in Docker, without changing that machine. This is
how the results in the README were produced (RTX 4000 SFF Ada, driver 550,
openSUSE Leap 15.5, Docker 25).

The cluster is kind: three Docker containers. The GPU node gets the host's
`nvidia-smi` and its library as read-only mounts. kind nodes are privileged,
so they already see `/dev/nvidia*` and the host's kernel log.

## What is and is not touched

- Other containers, Docker's settings, the firewall: not touched. No Docker
  restart, no NVIDIA runtime change.
- The GPU: only read. The reset command is removed from the agent's settings
  in step 3, and reboot is off by default.
- Added: one folder, three containers, and a Docker network named `kind`.
- A kind node's "reboot" or "drain" only ever affects that container.

## 1. Create the cluster

```sh
mkdir -p ~/mekanik-test && cd ~/mekanik-test
curl -fsSLo kind https://github.com/kubernetes-sigs/kind/releases/download/v0.33.0/kind-linux-amd64
chmod +x kind
LIB=$(readlink -f "$(ldconfig -p | awk '/libnvidia-ml.so.1 .*x86-64/ {print $NF; exit}')")
cat > kind.yaml <<YAML
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
name: mekanik-test
nodes:
- role: control-plane
- role: worker
- role: worker
  labels:
    nvidia.com/gpu.present: "true"
  extraMounts:
  - hostPath: $(command -v nvidia-smi)
    containerPath: /usr/bin/nvidia-smi
    readOnly: true
  - hostPath: $LIB
    containerPath: /usr/lib/x86_64-linux-gnu/libnvidia-ml.so.1
    readOnly: true
YAML
./kind create cluster --config kind.yaml --kubeconfig "$PWD/kubeconfig" --wait 180s
```

`--kubeconfig` keeps kind away from `~/.kube/config`. On a host that still
uses cgroup v1 (`stat -fc %T /sys/fs/cgroup` prints `tmpfs`), add
`image: kindest/node:v1.34.11` to each node: newer kubelets refuse cgroup v1.

A helper that runs kubectl inside the cluster, so none is installed on the host:

```sh
printf '#!/bin/sh\nexec docker exec -i mekanik-test-control-plane kubectl --kubeconfig /etc/kubernetes/admin.conf "$@"\n' > k
chmod +x k
docker exec mekanik-test-worker2 nvidia-smi -L
```

The last line must list the real GPU.

## 2. Install Mekanik

```sh
./k apply -f https://github.com/mekanik-sh/mekanik/releases/latest/download/install.yaml
./k get pods -n mekanik-system -o wide
```

Expect the agent on `mekanik-test-worker2` and the controller on another node.

## 3. Remove the reset command

```sh
./k get cm -n mekanik-system mekanik-agent-config -o yaml \
  | sed -e '/^      resetGPU:/d' -e '/resourceVersion:/d' -e '/uid:/d' -e '/creationTimestamp:/d' \
  | ./k replace -f -
./k rollout restart -n mekanik-system ds/mekanik-agent
```

From here no action can reset the card. To change a check setting later,
edit the same ConfigMap and restart the agent the same way.

## 4. Healthy baseline

```sh
N=mekanik-test-worker2
./k get node $N -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}' | grep GPU
./k get node $N -o jsonpath='{.metadata.annotations}' | tr ',' '\n' | grep mekanik
```

Expect four `GPU...=False` conditions, a `device-uuids` annotation with the
card's UUID and a `healthy-cycles` count that climbs.

## 5. Dry run

Apply a policy with `dryRun: true` that lists `GPUThermal` and `GPUMissing`
with `tolerationDuration: 1m`, `actions: [KillPods, Replace]`,
`settleDuration: 30s` and `replace.strategy: None`. Then fake a fault:

- overheating: set `maxTemperatureC` below the card's temperature;
- missing GPU: set `expectedCount` one higher than the machine has.

```sh
./k get remediationpolicy gpu-nodes
./k get remediationpolicy gpu-nodes -o yaml | sed -n '/^status:/,$p'
```

Expect `PROBLEM 1`, after a minute `WOULDREMEDIATE 1` and a plan entry, and
no taint on the node.

## 6. Real actions

Give the GPU node a pretend device, so a test pod counts as a GPU pod without
taking the real card from anything:

```sh
./k patch node $N --subresource=status --type=json \
  -p '[{"op":"add","path":"/status/capacity/example.com~1fake-gpu","value":"1"}]'
```

Start two pods on that node, one with the limit `example.com/fake-gpu: 1` and
one without. Keep the fault on and switch dry run off:

```sh
./k patch remediationpolicy gpu-nodes --type merge -p '{"spec":{"dryRun":false}}'
./k get nodes,noderemediations,pods -w
```

Expect, in order: the `problem` taint; the pod with the pretend device
deleted and the other left alone; after `actionTimeout` (10 minutes unless
set) a drain; the remediation `Isolated`, the node cordoned with the `failed`
taint, and a `QuarantinedDevice` for the card. Remove the fault and expect the
taints and the cordon to go within a minute.

## 7. Startup validation

```sh
./k taint node $N mekanik-sh.github.io/unvalidated=true:NoSchedule
```

The policy needs a `startup` section (for example
`startup: {requiredHealthyCycles: 2}`); without one startup validation is off
and the taint is never removed. While the card is quarantined the taint stays. Delete the record
(`./k delete quarantineddevices --all`) and expect the taint to be removed
after two healthy cycles.

## Not covered this way

- GPU reset and reboot: they would act on the real machine.
- A real Xid. One can be faked with a line written to `/dev/kmsg`, but that
  line stays in the host's kernel log until the next reboot.
- Pods that really hold the GPU: that needs the NVIDIA device plugin.

## Clean up

```sh
./kind delete cluster --name mekanik-test
cd ~ && rm -rf ~/mekanik-test
```
