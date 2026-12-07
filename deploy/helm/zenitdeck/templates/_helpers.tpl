{{/* Chart name. */}}
{{- define "zenitdeck.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Fully qualified app name. */}}
{{- define "zenitdeck.fullname" -}}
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

{{- define "zenitdeck.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Common labels. */}}
{{- define "zenitdeck.labels" -}}
helm.sh/chart: {{ include "zenitdeck.chart" . }}
{{ include "zenitdeck.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: zenitdeck
{{- end }}

{{/* Selector labels. */}}
{{- define "zenitdeck.selectorLabels" -}}
app.kubernetes.io/name: {{ include "zenitdeck.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: panel
{{- end }}

{{/* ServiceAccount name. */}}
{{- define "zenitdeck.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "zenitdeck.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/* Container image reference (digest wins over tag). */}}
{{- define "zenitdeck.image" -}}
{{- if .Values.image.digest }}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest }}
{{- else }}
{{- printf "%s:%s" .Values.image.repository (default (printf "v%s" .Chart.AppVersion) .Values.image.tag) }}
{{- end }}
{{- end }}

{{/* Port number from a listen address like ":8080" or "0.0.0.0:8080". */}}
{{- define "zenitdeck.listenPort" -}}
{{- $parts := splitList ":" . }}
{{- last $parts }}
{{- end }}

{{/* Environment shared by the panel and the migration init container. */}}
{{- define "zenitdeck.env" -}}
- name: ZENITDECK_DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ required "existingSecret.name is required" .Values.existingSecret.name }}
      key: {{ .Values.existingSecret.databaseUrlKey }}
- name: ZENITDECK_MASTER_KEY
  valueFrom:
    secretKeyRef:
      name: {{ .Values.existingSecret.name }}
      key: {{ .Values.existingSecret.masterKeyKey }}
{{- with .Values.extraEnv }}
{{ toYaml . }}
{{- end }}
{{- end }}
