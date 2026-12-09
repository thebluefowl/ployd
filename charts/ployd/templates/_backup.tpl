{{/* SPDX-License-Identifier: AGPL-3.0-only */}}

{{/* ------------------------------------------------------------------
     WP-32 backup and restore helpers (templates/postgres-cnpg.yaml,
     storage-versioning.yaml, ploydconfig.yaml, NOTES.txt).
     ------------------------------------------------------------------ */}}

{{/* The CloudNativePG Cluster's name; its app Secret is <name>-app
     (ployd-pg-app), which ployd.env.database reads in mode cnpg. */}}
{{- define "ployd.cnpg.cluster" -}}ployd-pg{{- end -}}
{{/* The barman-cloud ObjectStore holding the archive. */}}
{{- define "ployd.cnpg.objectStore" -}}ployd-pg-backup{{- end -}}
{{/* The CNPG-I plugin doing WAL archiving, base backups and recovery. */}}
{{- define "ployd.cnpg.plugin" -}}barman-cloud.cloudnative-pg.io{{- end -}}

{{- define "ployd.cnpg.enabled" -}}
{{- if eq (toString .Values.postgres.mode) "cnpg" }}true{{ end -}}
{{- end -}}

{{/* s3://<bucket>/<prefix> the backups go to. */}}
{{- define "ployd.backup.path" -}}
{{- $p := .Values.backup.objectStore.path | default (printf "s3://%s/backups/postgres" .Values.storage.bucket) -}}
{{- if not (hasPrefix "s3://" $p) -}}
{{- fail (printf "backup.objectStore.path must be s3://<bucket>/<prefix>, got %q" $p) -}}
{{- end -}}
{{- trimSuffix "/" $p -}}
{{- end -}}

{{- define "ployd.backup.endpoint" -}}
{{- .Values.backup.objectStore.endpoint | default .Values.storage.endpoint -}}
{{- end -}}

{{/* The Secret with the backup credentials, empty when there is none
     (then the IAM role of the pod is used: IRSA, workload identity). */}}
{{- define "ployd.backup.secret" -}}
{{- if .Values.backup.objectStore.existingSecret -}}
{{- .Values.backup.objectStore.existingSecret -}}
{{- else if or .Values.storage.existingSecret .Values.storage.accessKeyId -}}
{{- include "ployd.secret.s3" . -}}
{{- end -}}
{{- end -}}

{{/* One-time NOTES message about the install key (first install only, and
     not when the key came from values or from a restore). */}}
{{- define "ployd.notes.installKey" -}}
{{- if and .Release.IsInstall (not .Values.secrets.installKey) (not .Values.restore.enabled) }}

IMPORTANT: back up the install key now, once.

Every secret env var is encrypted with the install key in the Secret
{{ include "ployd.secret.installKey" . }} ({{ .Release.Namespace }}). Without it a Postgres backup is
useless: no secret can be decrypted. Export it and store the file outside
this cluster (a password manager or a vault), then delete the local copy:

  hack/export-install-key.sh -n {{ .Release.Namespace }} -r {{ .Release.Name }} > ployd-install-key.yaml

Restoring: docs/RESTORE.md.
{{- end }}
{{- if .Values.backup.enabled }}

Backups: {{ if include "ployd.cnpg.enabled" . }}CloudNativePG archives WAL continuously and takes a base backup
on "{{ .Values.backup.schedule }}" to {{ include "ployd.backup.path" . }}/{{ .Values.backup.serverName }}
(kept {{ .Values.backup.retention }}).{{ else }}postgres.mode is not cnpg: back up your Postgres with its own tooling.{{ end }}
{{- end }}
{{- end -}}
