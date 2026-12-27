{{- define "pgtenant-operator.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "pgtenant-operator.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else if contains .Chart.Name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{- define "pgtenant-operator.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{ include "pgtenant-operator.selectorLabels" . }}
{{- end }}

{{- define "pgtenant-operator.selectorLabels" -}}
app.kubernetes.io/name: {{ include "pgtenant-operator.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "pgtenant-operator.webhookService" -}}
{{ include "pgtenant-operator.fullname" . }}-webhook
{{- end }}

{{- define "pgtenant-operator.webhookSecret" -}}
{{ include "pgtenant-operator.fullname" . }}-webhook-cert
{{- end }}
