# tidewatch Helm chart

Installs the Tidewatch operator: CRDs (`TidePolicy`, `TideWorkload`, `TideEpisode`), RBAC, the manager Deployment and a secure metrics Service. It deploys the same objects as `make deploy` (`config/default`).

## Install

The chart is published to GHCR on release. After the first release:

```sh
helm install tidewatch oci://ghcr.io/aayushsss1/charts/tidewatch --version 0.1.0 \
  -n tidewatch-system --create-namespace
```

Until then, install from a checkout of the repository. The default image tag does not exist yet, so point the chart at an image you built and pushed (or loaded into your cluster, for example with `kind load docker-image`):

```sh
docker build -t <your-image>:<tag> .
helm install tidewatch ./charts/tidewatch -n tidewatch-system --create-namespace \
  --set image.repository=<your-image> --set image.tag=<tag>
```

CRDs live in `crds/`, so Helm installs them once and never upgrades or deletes them. Apply CRD changes yourself (`kubectl apply -f charts/tidewatch/crds`) on upgrade.

Enable the LLM agent:

```sh
kubectl -n tidewatch-system create secret generic tidewatch-llm --from-literal=apiKey=<key>
helm upgrade tidewatch ./charts/tidewatch -n tidewatch-system --set agent.provider=anthropic
```

## Values

| Key | Default | Description |
|---|---|---|
| `image.repository` | `ghcr.io/aayushsss1/tidewatch` | Operator image. |
| `image.tag` | `""` (chart appVersion) | Image tag. |
| `image.pullPolicy` | `IfNotPresent` | Pull policy. |
| `imagePullSecrets` | `[]` | Registry pull secrets. |
| `nameOverride`, `fullnameOverride` | `""` | Resource name overrides. |
| `serviceAccount.create` / `.name` / `.annotations` | `true` / `""` / `{}` | ServiceAccount settings. |
| `replicaCount` | `1` | Replicas; more than 1 needs `leaderElection.enabled`. |
| `leaderElection.enabled` | `true` | `--leader-elect` and its Role. |
| `operator.workers` | `8` | `--workers`: parallel evaluation workers, divided among the policies of a tick (`max(1, workers / policies)` each), so total concurrency is at most `max(workers, policies)`. |
| `operator.dryRun` | `false` | `--dry-run`: never write the scale subresource. |
| `operator.defaultTimeToReady` | `60s` | `--default-time-to-ready`. |
| `operator.allowCrossNamespacePolicies` | `false` | `--allow-cross-namespace-policies`: let a TidePolicy select workloads outside its own namespace. Off by default: a policy then acts only on its own namespace. Turn it on only if every namespace allowed to create TidePolicies is trusted with every namespace the policies can reach. |
| `operator.allowedPrometheusURLs` | `[]` | `--allowed-prometheus-urls` (rendered comma-separated): the Prometheus URLs policies may use. Scheme and host:port must match; the path is a prefix on a segment boundary. Empty accepts any URL. |
| `operator.slackWebhookSecret` | `""` | `--slack-webhook-secret`: Secret with key `webhookUrl`. When set, the chart also renders a Role that can `get` only that one Secret; when empty, the operator has no Secret access. |
| `approvals.enforceIdentity` | `true` | Render a `ValidatingAdmissionPolicy` and binding so `tidewatch.dev/approve` and `tidewatch.dev/reject` must be `<incident>@<caller's Kubernetes username>`. Rendered only when the cluster serves `admissionregistration.k8s.io/v1` `ValidatingAdmissionPolicy` (or `approvals.forceRender`). |
| `approvals.forceRender` | `false` | Render the policy without detecting the API; needed for `helm template` and GitOps rendering without `--api-versions`. |
| `agent.provider` | `none` | `--llm-provider`: `none`, `anthropic` or `openai` (any OpenAI-compatible server with tool calling; set `llm.baseURL` for a non-default server). |
| `agent.model` | `claude-sonnet-5-5` | `--llm-model`. |
| `agent.workers` | `4` | `--agent-workers`. |
| `agent.tokenBudgetPerHour` | `200000` | `--agent-token-budget-per-hour`. |
| `llm.existingSecret` | `tidewatch-llm` | Secret read into `TIDEWATCH_LLM_API_KEY` (optional reference). |
| `llm.key` | `apiKey` | Key within that Secret. |
| `llm.baseURL` | `""` | `--llm-base-url` for `agent.provider=openai` (for example `http://ollama.ollama:11434/v1`); empty means `https://api.openai.com/v1`. Rendered only when set. |
| `metrics.enabled` | `true` | Serve metrics and render the Service. |
| `metrics.port` | `8443` | Metrics port. |
| `metrics.secure` | `true` | HTTPS with token auth (`--metrics-secure`). |
| `metrics.enableHTTP2` | `false` | `--enable-http2`. |
| `metrics.service.type` / `.annotations` | `ClusterIP` / `{}` | Metrics Service. |
| `serviceMonitor.enabled` | `false` | Create a Prometheus Operator ServiceMonitor. |
| `serviceMonitor.interval`, `.scrapeTimeout`, `.labels` | unset | ServiceMonitor tuning. |
| `serviceMonitor.insecureSkipVerify` | `true` | Skip verification of the self-signed metrics cert. Ignored when a CA is configured. |
| `serviceMonitor.tlsCA.secretName` / `.configMapName` / `.key` | unset / unset / `ca.crt` | CA that Prometheus trusts for the metrics cert (same namespace as the release; set one). Requires `metrics.existingCertSecret` or cert-manager. |
| `serviceMonitor.serverName` | `<metrics-service>.<ns>.svc` | TLS server name to verify when a CA is configured. |
| `metrics.existingCertSecret` | `""` | Existing Secret (`tls.crt`, `tls.key`) the manager serves for metrics; use with `serviceMonitor.tlsCA`. Exclusive with cert-manager. |
| `metrics.certManager.enabled` | `false` | cert-manager issues the metrics serving cert, the manager mounts it and the ServiceMonitor verifies it. |
| `metrics.certManager.issuerRef` / `.secretName` | `{}` / `<release>-metrics-cert` | Existing (Cluster)Issuer to use instead of a chart-owned self-signed Issuer; Secret name. |
| `grafanaDashboard.enabled` | `false` | Render a ConfigMap with the Grafana dashboard. See [docs/observability.md](../../docs/observability.md). |
| `grafanaDashboard.labels`, `.annotations`, `.namespace` | `grafana_dashboard: "1"`, unset, release namespace | Sidecar label, e.g. `grafana_folder` annotation, target namespace. |
| `prometheusRule.enabled` | `false` | Create a PrometheusRule with the Tidewatch alerts. |
| `prometheusRule.labels`, `.namespace`, `.jobName`, `.runbookBaseURL` | unset | Extra labels (e.g. `release: kps`), namespace, scrape job label, runbook link base. |
| `prometheusRule.thresholds.*` | see values.yaml | Alert thresholds and `for` durations. |
| `rbac.createUserRoles` | `true` | metrics-reader and admin/editor/viewer ClusterRoles for the CRDs. |
| `healthProbePort` | `8081` | Probe port. |
| `resources` | 10m/64Mi requests, 500m/128Mi limits | Container resources. |
| `podSecurityContext`, `securityContext` | restricted PSS | Same as `config/manager`. |
| `nodeSelector`, `tolerations`, `affinity` | empty | Scheduling. |
| `priorityClassName` | `""` | Pod priority class. |
| `podAnnotations`, `podLabels` | `{}` | Extra pod metadata. |
| `extraArgs`, `extraEnv` | `[]` | Extra container args and env entries. |

## Metrics

With the default secure metrics, scrapers authenticate with a ServiceAccount token. Bind the `<release>-metrics-reader` ClusterRole to the scraper's identity.

### TLS verification trade-off

By default the manager serves a self-signed certificate that Prometheus cannot verify, so the ServiceMonitor sets `insecureSkipVerify: true`. Scraping works with no extra setup, but Prometheus then sends its ServiceAccount bearer token to whatever answers on the metrics Service address, without checking who it is. A pod that can intercept that traffic could capture a token that is accepted by anything that trusts it. Verify the certificate when the cluster network is shared or you do not fully trust it:

```sh
# cert-manager issues the cert, the pod mounts it, the ServiceMonitor verifies it (serverName and CA are automatic)
helm upgrade --install tidewatch ./charts/tidewatch -n tidewatch-system \
  --set serviceMonitor.enabled=true --set metrics.certManager.enabled=true

# or bring your own cert: a Secret with tls.crt and tls.key, plus the CA that signed it for Prometheus
helm upgrade --install tidewatch ./charts/tidewatch -n tidewatch-system \
  --set serviceMonitor.enabled=true --set metrics.existingCertSecret=metrics-cert \
  --set serviceMonitor.tlsCA.secretName=metrics-ca --set serviceMonitor.serverName=<name in your cert>
```

With `metrics.certManager.enabled`, the certificate covers `<release>-metrics-service.<ns>.svc` (and `.svc.cluster.local`); the Prometheus Operator reads the CA from the Secret in the release namespace.

## Development

`make helm-sync` (alias `helm-crds`) copies `config/crd/bases` into `crds/` and `config/rbac/role.yaml` into `files/role.yaml` (run it after `make manifests`); CI fails if they differ. `make helm-lint` lints the chart.
