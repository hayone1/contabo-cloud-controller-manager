{{/* Chart name, limited to 63 characters. */}}
{{- define "ccm.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/* Full name of the release objects. */}}
{{- define "ccm.fullname" -}}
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

{{- define "ccm.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "ccm.selectorLabels" -}}
app.kubernetes.io/name: {{ include "ccm.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "ccm.labels" -}}
helm.sh/chart: {{ include "ccm.chart" . }}
{{ include "ccm.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/component: cloud-controller-manager
{{- end -}}

{{- define "ccm.serviceAccountName" -}}
{{- default (include "ccm.fullname" .) .Values.serviceAccount.name -}}
{{- end -}}

{{- define "ccm.secretName" -}}
{{- default (include "ccm.fullname" .) .Values.credentials.existingSecret -}}
{{- end -}}

{{- define "ccm.image" -}}
{{- if .Values.image.digest -}}
{{ .Values.image.repository }}@{{ .Values.image.digest }}
{{- else -}}
{{ .Values.image.repository }}:{{ default .Chart.AppVersion .Values.image.tag }}
{{- end -}}
{{- end -}}

{{/* Fails early with a clear message when values cannot work. */}}
{{- define "ccm.validate" -}}
{{- if not .Values.credentials.existingSecret -}}
{{- with .Values.credentials -}}
{{- if not (and .clientID .clientSecret .apiUser .apiPassword) -}}
{{- fail "Set credentials.existingSecret, or set all of credentials.clientID, clientSecret, apiUser and apiPassword" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if not .Values.controllers -}}
{{- fail "controllers must name at least 1 controller" -}}
{{- end -}}
{{- end -}}
