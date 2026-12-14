{{/* Chart name. */}}
{{- define "tidewatch.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Fully qualified resource name prefix. */}}
{{- define "tidewatch.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{- define "tidewatch.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Selector labels; match config/manager so kustomize and Helm pods look alike. */}}
{{- define "tidewatch.selectorLabels" -}}
control-plane: controller-manager
app.kubernetes.io/name: {{ include "tidewatch.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "tidewatch.labels" -}}
helm.sh/chart: {{ include "tidewatch.chart" . }}
{{ include "tidewatch.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "tidewatch.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "tidewatch.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{- define "tidewatch.image" -}}
{{- printf "%s:%s" .Values.image.repository (default .Chart.AppVersion .Values.image.tag) }}
{{- end }}

{{/* Name of the Secret that holds the metrics serving certificate (cert-manager mode). */}}
{{- define "tidewatch.metricsCertSecret" -}}
{{- if .Values.metrics.existingCertSecret -}}{{ .Values.metrics.existingCertSecret }}{{- else -}}{{ default (printf "%s-metrics-cert" (include "tidewatch.fullname" .)) .Values.metrics.certManager.secretName }}{{- end -}}
{{- end }}

{{/* Verification is on when cert-manager issues the cert or a CA is provided. */}}
{{- define "tidewatch.metricsVerified" -}}
{{- if or .Values.metrics.certManager.enabled .Values.serviceMonitor.tlsCA.secretName .Values.serviceMonitor.tlsCA.configMapName -}}true{{- end -}}
{{- end }}

{{/* The manager serves a mounted certificate (cert-manager or existing Secret). */}}
{{- define "tidewatch.metricsCertMounted" -}}
{{- if or .Values.metrics.certManager.enabled .Values.metrics.existingCertSecret -}}true{{- end -}}
{{- end }}
