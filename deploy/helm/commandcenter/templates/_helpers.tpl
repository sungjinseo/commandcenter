{{- define "commandcenter.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "commandcenter.fullname" -}}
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

{{- define "commandcenter.selectorLabels" -}}
app.kubernetes.io/name: {{ include "commandcenter.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "commandcenter.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "commandcenter.selectorLabels" . }}
app.kubernetes.io/version: {{ include "commandcenter.tag" . | trunc 63 | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "commandcenter.tag" -}}
{{- default .Chart.AppVersion .Values.image.tag }}
{{- end }}

{{/* repository:tag, plus @digest when image.digest pins it. */}}
{{- define "commandcenter.image" -}}
{{- .Values.image.repository }}:{{ include "commandcenter.tag" . }}{{ with .Values.image.digest }}@{{ . }}{{ end }}
{{- end }}

{{- define "commandcenter.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "commandcenter.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{- define "commandcenter.configSecret" -}}
{{- default (printf "%s-config" (include "commandcenter.fullname" .)) .Values.config.existingSecret }}
{{- end }}

{{/* "true" when replicaCount asks for more than one pod: a Deployment on one shared claim. */}}
{{- define "commandcenter.ha" -}}
{{- if and (gt (int .Values.replicaCount) 1) (not .Values.replication.enabled) }}true{{ end }}
{{- end }}

{{/* "true" with blob replication: a StatefulSet whose pods each have a volume of their own. */}}
{{- define "commandcenter.replication" -}}
{{- if .Values.replication.enabled }}true{{ end }}
{{- end }}

{{/* The pods of replication: replicaCount, where 1 (the default) means 3. */}}
{{- define "commandcenter.replicas" -}}
{{- $n := int .Values.replicaCount }}
{{- if eq $n 1 }}3{{ else if lt $n 3 }}{{ fail "replication needs replicaCount >= 3: a write needs 2 replicas, and 3 keep it going while one is down" }}{{ else }}{{ $n }}{{ end }}
{{- end }}

{{/* The headless Service that gives the replication pods their stable names. */}}
{{- define "commandcenter.peerService" -}}
{{- include "commandcenter.fullname" . }}-replicas
{{- end }}

{{/* Where replication's TLS Secret is mounted. */}}
{{- define "commandcenter.clusterTLSDir" -}}
/etc/commandcenter-cluster-tls
{{- end }}

{{/* The claim the pod mounts at /data: existingClaim, or with more than one pod the shared one. */}}
{{- define "commandcenter.claim" -}}
{{- if .Values.persistence.existingClaim }}{{ .Values.persistence.existingClaim }}
{{- else if include "commandcenter.ha" . }}{{ include "commandcenter.fullname" . }}-data{{ end }}
{{- end }}

{{/* affinity, or with more than one pod and none set: pods preferably on different nodes. */}}
{{- define "commandcenter.affinity" -}}
{{- if .Values.affinity }}
{{- toYaml .Values.affinity }}
{{- else if or (include "commandcenter.ha" .) (include "commandcenter.replication" .) -}}
podAntiAffinity:
  preferredDuringSchedulingIgnoredDuringExecution:
    - weight: 100
      podAffinityTerm:
        topologyKey: kubernetes.io/hostname
        labelSelector:
          matchLabels:
            {{- include "commandcenter.selectorLabels" . | nindent 12 }}
{{- end }}
{{- end }}

{{/*
"true" when the server uses an external PostgreSQL: database.existingSecret, a URL in
config.extra or COMMANDCENTER_DATABASE_URL in extraEnv.
*/}}
{{- define "commandcenter.externalDatabase" -}}
{{- $url := or .Values.database.existingSecret (dig "database" "url" "" (.Values.config.extra | default dict)) }}
{{- range .Values.extraEnv }}{{ if eq (.name | default "") "COMMANDCENTER_DATABASE_URL" }}{{ $url = true }}{{ end }}{{ end }}
{{- if $url }}true{{ end }}
{{- end }}

{{/* "true" when the chart runs the bundled PostgreSQL (postgresql.yaml). */}}
{{- define "commandcenter.postgresql" -}}
{{- if and .Values.postgresql.enabled (not (include "commandcenter.externalDatabase" .)) }}true{{ end }}
{{- end }}

{{- define "commandcenter.postgresql.fullname" -}}
{{- printf "%s-postgresql" (include "commandcenter.fullname" . | trunc 41 | trimSuffix "-") }}
{{- end }}

{{- define "commandcenter.postgresql.image" -}}
{{- with .Values.postgresql.image }}{{ .repository }}:{{ .tag }}{{ with .digest }}@{{ . }}{{ end }}{{ end }}
{{- end }}

{{- define "commandcenter.postgresql.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "commandcenter.postgresql.selectorLabels" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/* Not the server's labels: its Service and PodDisruptionBudget must not select these pods. */}}
{{- define "commandcenter.postgresql.selectorLabels" -}}
app.kubernetes.io/name: postgresql
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/part-of: {{ include "commandcenter.name" . }}
{{- end }}

{{/* Settings that would otherwise be ignored without a word, or fail only after the install. */}}
{{- define "commandcenter.validate" -}}
{{- with .Values.config }}
{{- if and .existingSecret (or .baseURL .adminPasswordHash .anonymousRead .repositories .extra) }}
{{- fail "config.existingSecret is set, so config.baseURL, anonymousRead, adminPasswordHash, repositories and extra are not used: put them in that Secret's config.yaml" }}
{{- end }}
{{- if and $.Values.secretKey.existingSecret (hasKey (.extra | default dict) "secretKeyFile") }}
{{- fail "set secretKey.existingSecret or config.extra.secretKeyFile, not both: the server refuses to start with two keys" }}
{{- end }}
{{- end }}
{{- if not (or .Values.postgresql.enabled (include "commandcenter.externalDatabase" .)) }}
{{- fail "no database configured: Command Center needs PostgreSQL. Set database.existingSecret to a Secret with the URL (or config.extra.database.url, or COMMANDCENTER_DATABASE_URL in extraEnv), or postgresql.enabled to true for the bundled one" }}
{{- end }}
{{- if and (include "commandcenter.ha" .) (not (has "ReadWriteMany" .Values.persistence.accessModes)) (not .Values.persistence.existingClaim) }}
{{- fail "replicaCount above 1 needs one volume every pod mounts: set persistence.accessModes to [ReadWriteMany] (NFS, CephFS, EFS, ...) or persistence.existingClaim to such a claim" }}
{{- end }}
{{- if include "commandcenter.replication" . }}
{{- $_ := include "commandcenter.replicas" . }}
{{- if or .Values.persistence.existingClaim (has "ReadWriteMany" .Values.persistence.accessModes) }}
{{- fail "replication.enabled gives every pod a volume of its own (ReadWriteOnce): unset persistence.existingClaim and keep ReadWriteMany out of persistence.accessModes. One volume shared by several pods is replicaCount above 1 without replication" }}
{{- end }}
{{- $key := or .Values.secretKey.existingSecret (hasKey (.Values.config.extra | default dict) "secretKeyFile") }}
{{- range .Values.extraEnv }}{{ if eq (.name | default "") "COMMANDCENTER_SECRET_KEY" }}{{ $key = true }}{{ end }}{{ end }}
{{- if not $key }}
{{- fail "replication needs the secret key, the same in every pod: set secretKey.existingSecret (or config.extra.secretKeyFile, or COMMANDCENTER_SECRET_KEY in extraEnv)" }}
{{- end }}
{{- $port := int .Values.replication.port }}
{{- if or (eq $port 8081) (and .Values.s3.enabled (eq $port (int .Values.s3.port))) }}
{{- fail "replication.port must differ from the HTTP port 8081 and from s3.port" }}
{{- end }}
{{- end }}
{{- /* The pods' controller-revision-hash label is the StatefulSet's name plus 11 characters. */}}
{{- if gt (len (include "commandcenter.fullname" .)) 52 }}
{{- fail "the name is longer than 52 characters, too long for a StatefulSet: set fullnameOverride, or use a shorter release name" }}
{{- end }}
{{- end }}

{{/*
config.yaml rendered from .Values.config (not used with config.existingSecret). config.extra comes
first and the chart's keys go on top: listen and dataDir must match the pod's port and volume.
*/}}
{{- define "commandcenter.configYAML" -}}
{{- $c := deepCopy (.Values.config.extra | default dict) -}}
{{- $_ := set $c "listen" ":8081" -}}
{{- $_ := set $c "dataDir" "/data" -}}
{{- $_ := set $c "baseURL" (required "config.baseURL is required: the address clients use" .Values.config.baseURL) -}}
{{- $_ := set $c "anonymousRead" .Values.config.anonymousRead -}}
{{- if not (hasKey $c "users") }}
{{- $hash := required "config.adminPasswordHash is required: docker run --rm -i <image> hash-password" .Values.config.adminPasswordHash -}}
{{- $_ := set $c "users" (list (dict "name" "admin" "passwordHash" $hash "roles" (list "admin"))) -}}
{{- end }}
{{- with .Values.config.repositories }}{{ $_ := set $c "repositories" . }}{{ end -}}
{{- if .Values.s3.enabled }}{{ $_ := set $c "s3" (dict "listen" (printf ":%v" .Values.s3.port) "region" .Values.s3.region) }}{{ end -}}
{{- if .Values.replication.enabled }}
{{- $cl := dict "replication" true "listen" (printf ":%v" .Values.replication.port) }}
{{- if .Values.replication.tls.secretName }}
{{- $dir := include "commandcenter.clusterTLSDir" . }}
{{- $_ := set $cl "tls" (dict "certFile" (printf "%s/tls.crt" $dir) "keyFile" (printf "%s/tls.key" $dir) "caFile" (printf "%s/ca.crt" $dir)) }}
{{- end }}
{{- $_ := set $c "cluster" $cl }}
{{- end -}}
{{- toYaml $c }}
{{- end }}

{{/*
Hash of the keys the server reads on every start. The others (config.AccessKeys and repositories
in the server) are imported into the database on the first start and ignored later, so a change to them
must not restart the pod for nothing.
*/}}
{{- define "commandcenter.configChecksum" -}}
{{- omit (include "commandcenter.configYAML" . | fromYaml) "users" "roles" "anonymousRead" "baseURL" "maxUploadMiB" "repositories" | toYaml | sha256sum }}
{{- end }}
