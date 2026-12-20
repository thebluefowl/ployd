{{/* SPDX-License-Identifier: AGPL-3.0-only */}}

{{- define "ployd.name" -}}
{{- .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "ployd.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{/* Labels every object gets. app.kubernetes.io/managed-by is set by Helm
     on chart objects; objects Ployd creates at runtime use managed-by=ployd. */}}
{{- define "ployd.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
app.kubernetes.io/name: {{ include "ployd.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: ployd
{{- end -}}

{{- define "ployd.selector" -}}
app.kubernetes.io/name: {{ include "ployd.name" .root }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{- define "ployd.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "ployd.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{/* ployd.image: dict "root" $ "name" "ployd-api" */}}
{{- define "ployd.image" -}}
{{- printf "%s/%s:%s" .root.Values.image.repository .name (default .root.Chart.AppVersion .root.Values.image.tag) -}}
{{- end -}}

{{/* ------------------------------------------------------------------
     Shared environment (kind harness, wave 4). Every Ployd component
     includes "ployd.commonEnv" in its container's env:

       env:
         {{- include "ployd.commonEnv" . | nindent 12 }}

     and, if it needs the install key (envelope encryption), the volume
     and mount helpers below. The finer helpers (ployd.env.*) let a
     component take only what it needs; commonEnv is all of them.
     ------------------------------------------------------------------ */}}

{{/* Names of the Secrets the chart creates (fixed: other components and
     the docs refer to them by name). */}}
{{/* ployd.postgres.mode: dev | cnpg | external (postgres.mode; empty is
     dev when postgres.dev.enabled, else external). */}}
{{- define "ployd.postgres.mode" -}}
{{- $m := .Values.postgres.mode | default "" -}}
{{- if $m -}}
{{- if not (has $m (list "dev" "cnpg" "external")) -}}
{{- fail (printf "postgres.mode must be dev, cnpg or external, not %q" $m) -}}
{{- end -}}
{{- $m -}}
{{- else if .Values.postgres.dev.enabled -}}dev
{{- else -}}external
{{- end -}}
{{- end -}}

{{/* The Secret and key every component reads PLOYD_DATABASE_URL from:
       dev       ployd-database / url (made by the chart)
       cnpg      ployd-pg-app / uri (made by CloudNativePG for Cluster ployd-pg)
       external  postgres.external.existingSecret / postgres.external.key,
                 else postgres.existingSecret / url, else ployd-database / url
                 (made by the chart from postgres.url) */}}
{{- define "ployd.secret.database" -}}
{{- $m := include "ployd.postgres.mode" . -}}
{{- if eq $m "cnpg" -}}ployd-pg-app
{{- else if and (eq $m "external") .Values.postgres.external.existingSecret -}}{{ .Values.postgres.external.existingSecret }}
{{- else if and (eq $m "external") .Values.postgres.existingSecret -}}{{ .Values.postgres.existingSecret }}
{{- else -}}ployd-database
{{- end -}}
{{- end -}}
{{- define "ployd.secret.databaseKey" -}}
{{- $m := include "ployd.postgres.mode" . -}}
{{- if eq $m "cnpg" -}}uri
{{- else if and (eq $m "external") .Values.postgres.external.existingSecret -}}{{ .Values.postgres.external.key | default "uri" }}
{{- else -}}url
{{- end -}}
{{- end -}}
{{/* Whether the chart makes the ployd-database Secret itself. */}}
{{- define "ployd.postgres.chartSecret" -}}
{{- $m := include "ployd.postgres.mode" . -}}
{{- if eq $m "dev" -}}true
{{- else if and (eq $m "external") (not .Values.postgres.external.existingSecret) (not .Values.postgres.existingSecret) .Values.postgres.url -}}true
{{- end -}}
{{- end -}}
{{- define "ployd.secret.s3" -}}
{{- default "ployd-s3" .Values.storage.existingSecret -}}
{{- end -}}
{{- define "ployd.secret.github" -}}
{{- default "ployd-github" .Values.github.existingSecret -}}
{{- end -}}
{{- define "ployd.secret.edgeToken" -}}{{ .Values.edge.tokenSecret.name | default "ployd-edge-token" }}{{- end -}}
{{- define "ployd.secret.edgeTokenKey" -}}{{ .Values.edge.tokenSecret.key | default "token" }}{{- end -}}
{{- define "ployd.secret.installKey" -}}{{ .Values.secrets.installKeyExistingSecret | default "ployd-install-key" }}{{- end -}}
{{- define "ployd.secret.devBootstrap" -}}ployd-dev-bootstrap{{- end -}}

{{/* ployd.secretValue: the decoded value of key in an existing Secret, or
     default. Keeps generated secrets stable across upgrades (lookup is
     empty under helm template, which then shows a fresh value).
     dict "root" $ "name" "ployd-github" "key" "webhook-secret" "default" "x" */}}
{{- define "ployd.secretValue" -}}
{{- $s := lookup "v1" "Secret" .root.Release.Namespace .name -}}
{{- if and $s $s.data (hasKey $s.data .key) -}}
{{- index $s.data .key | b64dec -}}
{{- else -}}
{{- .default -}}
{{- end -}}
{{- end -}}

{{/* The dev Postgres' DSN (postgres.dev.enabled). */}}
{{- define "ployd.postgres.devURL" -}}
{{- $d := .Values.postgres.dev -}}
{{- printf "postgres://%s:%s@ployd-postgres.%s.svc:5432/%s?sslmode=disable" $d.user $d.password .Release.Namespace $d.database -}}
{{- end -}}

{{- define "ployd.env.database" -}}
- name: PLOYD_DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ include "ployd.secret.database" . }}
      key: {{ include "ployd.secret.databaseKey" . }}
{{- end -}}

{{/* Where logs and metrics are (observability.level): ployd-api reads them
     for the dashboard; off leaves the URLs empty. */}}
{{- define "ployd.observability.lokiURL" -}}
{{- $o := .Values.observability -}}
{{- if $o.lokiURL -}}{{ $o.lokiURL }}
{{- else if has $o.level (list "lite" "full") -}}http://loki.ployd-observability.svc:3100
{{- end -}}
{{- end -}}
{{/* "true" when the log collector DaemonSet is rendered: there is a Loki to
     push to and the level is not off. */}}
{{- define "ployd.observability.collector" -}}
{{- if and (ne .Values.observability.level "off") (include "ployd.observability.lokiURL" .) -}}true{{- end -}}
{{- end -}}
{{- define "ployd.observability.prometheusURL" -}}
{{- $o := .Values.observability -}}
{{- if $o.prometheusURL -}}{{ $o.prometheusURL }}
{{- else if has $o.level (list "lite" "full") -}}http://prometheus.ployd-observability.svc:9090
{{- end -}}
{{- end -}}
{{- define "ployd.env.observability" -}}
- name: PLOYD_OBSERVABILITY_LEVEL
  value: {{ .Values.observability.level | quote }}
- name: PLOYD_LOKI_URL
  value: {{ include "ployd.observability.lokiURL" . | quote }}
- name: PLOYD_PROMETHEUS_URL
  value: {{ include "ployd.observability.prometheusURL" . | quote }}
{{- $a := .Values.observability.auth }}
{{- if and $a.secretName (eq $a.type "bearer") }}
- name: PLOYD_OBSERVABILITY_TOKEN
  valueFrom:
    secretKeyRef: { name: {{ $a.secretName | quote }}, key: token }
{{- else if and $a.secretName (eq $a.type "basic") }}
- name: PLOYD_OBSERVABILITY_USERNAME
  valueFrom:
    secretKeyRef: { name: {{ $a.secretName | quote }}, key: username }
- name: PLOYD_OBSERVABILITY_PASSWORD
  valueFrom:
    secretKeyRef: { name: {{ $a.secretName | quote }}, key: password }
{{- end }}
{{- if and $a.secretName $a.ca }}
- name: PLOYD_OBSERVABILITY_CA_FILE
  value: /var/run/ployd/observability-ca/ca.crt
{{- end }}
{{- end -}}

{{- define "ployd.env.s3" -}}
- name: PLOYD_S3_ENDPOINT
  value: {{ .Values.storage.endpoint | quote }}
- name: PLOYD_S3_BUCKET
  value: {{ .Values.storage.bucket | quote }}
- name: PLOYD_S3_REGION
  value: {{ .Values.storage.region | quote }}
- name: AWS_ACCESS_KEY_ID
  valueFrom:
    secretKeyRef:
      name: {{ include "ployd.secret.s3" . }}
      key: access-key-id
      optional: true
- name: AWS_SECRET_ACCESS_KEY
  valueFrom:
    secretKeyRef:
      name: {{ include "ployd.secret.s3" . }}
      key: secret-access-key
      optional: true
{{- end -}}

{{/* The GitHub App (installation tokens, the API's base URL): ployd-api
     and ployd-build. */}}
{{- define "ployd.env.githubApp" -}}
- name: PLOYD_GITHUB_API_URL
  value: {{ .Values.github.apiURL | quote }}
- name: PLOYD_GITHUB_APP_ID
  value: {{ .Values.github.appId | toString | quote }}
- name: PLOYD_GITHUB_APP_PRIVATE_KEY
  valueFrom:
    secretKeyRef:
      name: {{ include "ployd.secret.github" . }}
      key: app-private-key
      optional: true
{{- end -}}

{{/* Sign-in with GitHub (OAuth app) and push webhooks: ployd-api only. */}}
{{- define "ployd.env.githubWeb" -}}
- name: PLOYD_GITHUB_OAUTH_URL
  value: {{ .Values.github.webURL | quote }}
- name: PLOYD_GITHUB_CLIENT_ID
  value: {{ .Values.github.clientId | quote }}
- name: PLOYD_GITHUB_CLIENT_SECRET
  valueFrom:
    secretKeyRef:
      name: {{ include "ployd.secret.github" . }}
      key: client-secret
      optional: true
- name: PLOYD_GITHUB_WEBHOOK_SECRET
  valueFrom:
    secretKeyRef:
      name: {{ include "ployd.secret.github" . }}
      key: webhook-secret
      optional: true
{{- end -}}

{{- define "ployd.env.edgeToken" -}}
- name: PLOYD_EDGE_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ include "ployd.secret.edgeToken" . }}
      key: {{ include "ployd.secret.edgeTokenKey" . }}
{{- end -}}

{{/* ployd.commonEnv: what ployd-api and ployd-build both read: the
     database, object storage, the GitHub App and where the install key is
     mounted. Other components take the finer helpers they need (the
     operator only ployd.env.database, the edge ployd.env.s3 and its
     token). */}}
{{- define "ployd.commonEnv" -}}
{{ include "ployd.env.database" . }}
{{ include "ployd.env.s3" . }}
{{ include "ployd.env.githubApp" . }}
{{ include "ployd.env.observability" . }}
- name: PLOYD_INSTALL_KEY_DIR
  value: /var/run/ployd/install-key
{{- end -}}

{{/* The install key Secret as a pod volume and its mount at
     /var/run/ployd/install-key (internal/crypto/envelope KeysFromDir):
       volumes:
         {{- include "ployd.installKeyVolume" . | nindent 8 }}
       volumeMounts:
         {{- include "ployd.installKeyVolumeMount" . | nindent 12 }} */}}
{{- define "ployd.installKeyVolume" -}}
- name: install-key
  secret:
    secretName: {{ include "ployd.secret.installKey" . }}
    defaultMode: 0400
{{- end -}}
{{- define "ployd.installKeyVolumeMount" -}}
- name: install-key
  mountPath: /var/run/ployd/install-key
  readOnly: true
{{- end -}}

{{/* OIDC sign-in (WP-18a): ployd-api only; nothing when no issuer. */}}
{{- define "ployd.secret.oidc" -}}
{{- default "ployd-oidc" .Values.signIn.oidc.existingSecret -}}
{{- end -}}
{{- define "ployd.env.oidc" -}}
{{- $o := .Values.signIn.oidc -}}
{{- if $o.issuer }}
- name: PLOYD_OIDC_ISSUER
  value: {{ $o.issuer | quote }}
- name: PLOYD_OIDC_CLIENT_ID
  value: {{ required "signIn.oidc.clientId is required with signIn.oidc.issuer" $o.clientId | quote }}
- name: PLOYD_OIDC_CLIENT_SECRET
  valueFrom:
    secretKeyRef:
      name: {{ include "ployd.secret.oidc" . }}
      key: client-secret
      optional: true
- name: PLOYD_OIDC_SCOPES
  value: {{ join "," $o.scopes | quote }}
- name: PLOYD_OIDC_GROUPS_CLAIM
  value: {{ $o.groupsClaim | quote }}
- name: PLOYD_OIDC_DISPLAY_NAME
  value: {{ $o.displayName | quote }}
- name: PLOYD_OIDC_TEAM_MAPPING
  value: {{ $o.teamMapping | toJson | quote }}
{{- end }}
{{- end -}}

{{/* ployd.affinity: the component's affinity value, else a preferred
     spread over nodes (as ployd-edge). dict "root" $ "component" "api"
     "affinity" .Values.api.affinity */}}
{{- define "ployd.affinity" -}}
affinity:
{{- with .affinity }}
  {{- toYaml . | nindent 2 }}
{{- else }}
  podAntiAffinity:
    preferredDuringSchedulingIgnoredDuringExecution:
      - weight: 100
        podAffinityTerm:
          topologyKey: kubernetes.io/hostname
          labelSelector:
            matchLabels:
              {{- include "ployd.selector" (dict "root" .root "component" .component) | nindent 14 }}
{{- end }}
{{- end -}}

{{/* ployd.pdb: a PodDisruptionBudget (one pod may go) when replicas > 1.
     dict "root" $ "component" "api" "name" "<name>" "replicas" 2 */}}
{{- define "ployd.pdb" -}}
{{- if gt (int .replicas) 1 }}
---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: {{ .name }}
  namespace: {{ .root.Release.Namespace }}
  labels:
    {{- include "ployd.labels" .root | nindent 4 }}
    app.kubernetes.io/component: {{ .component }}
spec:
  minAvailable: 1
  selector:
    matchLabels:
      {{- include "ployd.selector" (dict "root" .root "component" .component) | nindent 6 }}
{{- end }}
{{- end -}}
