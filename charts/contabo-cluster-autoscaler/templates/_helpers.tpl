{{/* Chart name, limited to 63 characters. */}}
{{- define "cas.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/* Full name of the release objects. */}}
{{- define "cas.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "cas.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "cas.selectorLabels" -}}
app.kubernetes.io/name: {{ include "cas.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "cas.labels" -}}
helm.sh/chart: {{ include "cas.chart" . }}
{{ include "cas.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/component: cluster-autoscaler
{{- end -}}

{{- define "cas.serviceAccountName" -}}
{{- default (include "cas.fullname" .) .Values.serviceAccount.name -}}
{{- end -}}

{{- define "cas.secretName" -}}
{{- default (include "cas.fullname" .) .Values.credentials.existingSecret -}}
{{- end -}}

{{/* An image reference from repository, tag and digest. */}}
{{- define "cas.image" -}}
{{- if .digest -}}
{{ .repository }}@{{ .digest }}
{{- else -}}
{{ .repository }}:{{ .tag }}
{{- end -}}
{{- end -}}

{{/* Fails early with a clear message when values cannot work. */}}
{{- define "cas.validate" -}}
{{- if not .Values.credentials.existingSecret -}}
{{- with .Values.credentials -}}
{{- if not (and .clientID .clientSecret .apiUser .apiPassword) -}}
{{- fail "Set credentials.existingSecret, or set all of credentials.clientID, clientSecret, apiUser and apiPassword" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if not .Values.talos.existingSecret -}}
{{- fail "Set talos.existingSecret to a Secret with the worker configuration of the cluster" -}}
{{- end -}}
{{- if not .Values.config.cluster -}}
{{- fail "Set config.cluster, config.privateNetworkId, config.firewallId, config.nodeGroups and config.install.talosVersion" -}}
{{- end -}}
{{- end -}}
