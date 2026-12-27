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

{{/* Database URL environment variable shared by the panel and migrate containers. */}}
{{- define "zenitdeck.dbEnv" -}}
- name: ZENITDECK_DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ required "existingSecret.name is required" .Values.existingSecret.name }}
      key: {{ .Values.existingSecret.databaseUrlKey }}
{{- end }}

{{/* Runtime environment for the panel container (never includes migration credentials). */}}
{{- define "zenitdeck.env" -}}
{{- include "zenitdeck.dbEnv" . }}
{{- if .Values.existingSecret.masterKeyAsFile }}
- name: ZENITDECK_MASTER_KEY_FILE
  value: /run/secrets/zenitdeck/master-key
{{- else }}
- name: ZENITDECK_MASTER_KEY
  valueFrom:
    secretKeyRef:
      name: {{ .Values.existingSecret.name }}
      key: {{ .Values.existingSecret.masterKeyKey }}
{{- end }}
{{- with .Values.extraEnv }}
{{ toYaml . }}
{{- end }}
{{- end }}

{{/* Environment for the migrate init container (database URLs only; never receives the master key). */}}
{{- define "zenitdeck.migrateEnv" -}}
{{- include "zenitdeck.dbEnv" . }}
{{- if and .Values.migrationExistingSecret .Values.migrationExistingSecret.name }}
- name: ZENITDECK_MIGRATION_DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ .Values.migrationExistingSecret.name }}
      key: {{ .Values.migrationExistingSecret.databaseUrlKey | default "migration-database-url" }}
{{- else if .Values.existingSecret.migrationDatabaseUrlKey }}
- name: ZENITDECK_MIGRATION_DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ required "existingSecret.name is required" .Values.existingSecret.name }}
      key: {{ .Values.existingSecret.migrationDatabaseUrlKey }}
{{- end }}
{{- end }}

{{/*
URL of the signed agent releases tarball imported by the import-releases init
container: releases.import.url, else the GitHub release asset of releases.import.version.
*/}}
{{- define "zenitdeck.releasesURL" -}}
{{- $imp := .Values.releases.import -}}
{{- if $imp.url -}}
{{- if not (hasPrefix "https://" $imp.url) -}}
{{- fail "releases.import.url must be an https URL" -}}
{{- end -}}
{{- $imp.url -}}
{{- else -}}
{{- $v := required "releases.import.version or releases.import.url is required when releases.import.enabled" $imp.version -}}
{{- printf "https://github.com/zenit-hosting-de/zenitdeck/releases/download/%s/zenitdeck-agent-releases-%s.tar.gz" $v $v -}}
{{- end -}}
{{- end -}}
