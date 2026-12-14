# Getting started

This guide takes you from an empty cluster to a policy that scales a Deployment, first in a safe dry-run mode and then for real. For a throwaway local demo with traffic and a dashboard, jump to [Try the demo](#try-the-demo).

## Prerequisites

- Kubernetes 1.30 or later, with the `autoscaling/v1` Scale subresource available for the workloads you want to manage (Deployments work out of the box).
- [Helm](https://helm.sh) 3 and `kubectl`.
- A Prometheus the operator can reach over HTTP, holding a **load metric** for each workload, most commonly a request rate such as `http_requests_total`. Tidewatch forecasts whatever your query returns, so any single series per workload works (requests per second, queue depth, active sessions). More history gives better forecasts: the default forecasting window is 7 days (`forecasting.history: 168h`).
- No HorizontalPodAutoscaler on the same workloads. Tidewatch detects an HPA that targets a workload and refuses to scale it (see [Troubleshooting](troubleshooting.md)).

## Install the operator

Until the first release publishes the chart, install from a checkout of the repository. You need an operator image the cluster can pull; the chart default (`ghcr.io/aayushsss1/tidewatch`) only exists once a release is published.

```sh
git clone https://github.com/aayushsss1/tidewatch && cd tidewatch
helm install tidewatch ./charts/tidewatch -n tidewatch-system --create-namespace \
  --set image.repository=<your-image> --set image.tag=<tag>
```

After the release (`v0.1.0` is upcoming):

```sh
helm install tidewatch oci://ghcr.io/aayushsss1/charts/tidewatch --version 0.1.0 \
  -n tidewatch-system --create-namespace
```

Check it is running:

```sh
kubectl -n tidewatch-system get pods
kubectl get crd | grep tidewatch.dev   # tidepolicies, tideworkloads, tideepisodes
```

The chart installs the three CRDs from its `crds/` directory. Helm never upgrades or deletes CRDs, so apply CRD changes yourself on upgrade (`kubectl apply -f charts/tidewatch/crds`). All chart values are in the [chart README](https://github.com/aayushsss1/tidewatch/blob/main/charts/tidewatch/README.md).

## Your first policy (Shadow mode)

A `TidePolicy` selects workloads, says how to measure their load, and sets the guardrails. `mode: Shadow` is the default: Tidewatch forecasts and records every decision but never writes to the scale subresource.

```yaml
apiVersion: tidewatch.dev/v1alpha1
kind: TidePolicy
metadata:
  name: web
  namespace: default          # the policy's own namespace: it selects workloads only here unless the operator allows cross-namespace policies
spec:
  mode: Shadow
  prometheus:
    url: http://prometheus.monitoring.svc:9090
  selector:
    namespaces: [default]
    matchLabels:
      tidewatch.dev/enabled: "true"      # optional: only label-matching workloads
    kinds:
      - { apiVersion: apps/v1, kind: Deployment }
  load:
    defaultProfile: http
    profiles:
      http:
        # {{ .Namespace }}, {{ .Name }} and {{ .Kind }} are filled in per workload.
        query: sum(rate(http_requests_total{namespace="{{ .Namespace }}",app="{{ .Name }}"}[1m]))
        targetPerReplica: "50"     # load one replica can serve (here: requests per second)
  guardrails:
    maxReplicas: 10
```

```sh
kubectl apply -f policy.yaml
kubectl label deployment/<name> tidewatch.dev/enabled=true   # if you used matchLabels
kubectl get tidepolicy web
```

`load.headroom` (default `0.8`) means a replica is planned to run at 80% of `targetPerReplica`. Every field is described in the [configuration reference](configuration.md).

## Watch the decisions

The controller creates one `TideWorkload` per selected target, in the target's namespace.

```sh
kubectl get tideworkloads -n default -w
```

The columns show current and desired replicas, the forecast peak, the model Tidewatch currently trusts, the last action, and the mode. In Shadow mode the last action describes what it would have done. For the full story read the status:

```sh
kubectl get tideworkload <name> -n default -o yaml
```

Useful parts of `status`: `decisions` (newest first, at most 5, each with `desired`, `final`, a `verdict` such as `shadow`, `held`, `applied` or `clamped`, and `reasons` such as `max_step` or `cooldown`), `forecasts`, `accuracy` (sMAPE per model and lead time), `timeToReady`, and `conditions` (`Forecasting`, `Conflict`, `Paused`, `BudgetLimited`, ...).

The kubectl plugin handles agent approvals (it has no forecast views). Build it with `make build-plugin` (it writes `bin/kubectl-tidewatch`; put it on your `PATH`), then:

```sh
kubectl tidewatch pending -A
```

For graphs and alerts see [Observability](observability.md).

Let Shadow mode run until the `accuracy` entries show the forecast tracks your load and the `desired` column matches what you would have chosen.

## Switch to enforcing

```sh
kubectl patch tidepolicy web --type merge -p '{"spec":{"mode":"Active"}}'
```

In `Active` mode the engine writes the replica count through the scale subresource, always through the guardrails: `minReplicas`/`maxReplicas`, `scaleUp.maxStep` (default 5) and `cooldown` (60s), `scaleDown.maxStep` (default 2), `cooldown` (300s) and `stabilizationWindow` (10m), and the optional `maxTotalReplicas` budget. To pause one workload, annotate it `tidewatch.dev/paused: "true"`.

To keep the whole operator read-only regardless of policy mode, install with `--set operator.dryRun=true`.

## Enable the agent (optional)

The baseline works without an LLM. The agent only adds temporary capacity when something looks off, for example a flash sale described in your ops notes. See [The agent](agent.md) for details, data sent and costs.

1. Create the key Secret in the operator namespace and point the chart at a provider:

   ```sh
   kubectl -n tidewatch-system create secret generic tidewatch-llm --from-literal=apiKey=<key>
   helm upgrade tidewatch ./charts/tidewatch -n tidewatch-system --reuse-values --set agent.provider=anthropic
   ```

2. Turn it on per policy. Start with `approval: Manual`, where proposals wait for a human:

   ```yaml
   spec:
     agent:
       enabled: true
       approval: Manual        # or Auto
       context:
         notes: "Flash sale at 2026-12-01T14:00:00Z, expect ~4x on frontend"
   ```

3. Approve or reject proposals:

   ```sh
   kubectl tidewatch pending -A
   kubectl tidewatch approve <incident-id> -n default
   kubectl tidewatch reject  <incident-id> -n default
   ```

With `approval: Auto`, a proposal at or above `minConfidence` (default 0.6) is applied immediately, still within the guardrails.

## Uninstall

```sh
kubectl delete tidepolicy --all -A        # stops management; TideWorkloads are removed with their policy
helm uninstall tidewatch -n tidewatch-system
kubectl delete crd tidepolicies.tidewatch.dev tideworkloads.tidewatch.dev tideepisodes.tidewatch.dev
```

Helm leaves the CRDs in place, so the last command is what removes them (and any remaining `TideEpisode` objects). Deployments keep whatever replica count they had; Tidewatch does not restore a previous value.

## Try the demo

`make demo` builds a local kind cluster with kube-prometheus-stack, the operator, a three-service demo shop and a traffic generator with a 20-minute load cycle, and applies a policy. It needs Docker, kind, Helm, kubectl and Go. Watch `kubectl get tideworkloads -n shop -w` and see the frontend scale up before the peak. Set `ANTHROPIC_API_KEY` to also run the agent scenario (this makes paid LLM calls). Clean up with `make demo-down`. Details are in the [README](https://github.com/aayushsss1/tidewatch/blob/main/README.md#quickstart).
