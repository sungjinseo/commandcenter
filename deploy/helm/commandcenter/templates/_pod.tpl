{{/*
The pod template of the StatefulSet (replicaCount 1, or replication) and of the Deployment (more):
the same pod, whose data volume is the StatefulSet's claim template or the one claim all pods share.
With replication the pod also listens on the cluster port and advertises its stable name.
*/}}
{{- define "commandcenter.podTemplate" -}}
template:
  metadata:
    labels:
      {{- include "commandcenter.selectorLabels" . | nindent 6 }}
      {{- with .Values.podLabels }}
      {{- toYaml . | nindent 6 }}
      {{- end }}
    {{- if or (not .Values.config.existingSecret) .Values.podAnnotations }}
    annotations:
      {{- if not .Values.config.existingSecret }}
      # Only the keys read on every start: the imported ones are ignored after the first start.
      checksum/config: {{ include "commandcenter.configChecksum" . }}
      {{- end }}
      {{- with .Values.podAnnotations }}
      {{- toYaml . | nindent 6 }}
      {{- end }}
    {{- end }}
  spec:
    serviceAccountName: {{ include "commandcenter.serviceAccountName" . }}
    automountServiceAccountToken: false
    terminationGracePeriodSeconds: {{ .Values.terminationGracePeriodSeconds }}
    {{- with .Values.imagePullSecrets }}
    imagePullSecrets:
      {{- toYaml . | nindent 6 }}
    {{- end }}
    {{- with .Values.priorityClassName }}
    priorityClassName: {{ . }}
    {{- end }}
    securityContext:
      {{- toYaml .Values.podSecurityContext | nindent 6 }}
    {{- if include "commandcenter.postgresql" . }}
    # The server exits when the database does not answer; on a first install it would crash-loop
    # until the bundled PostgreSQL is up.
    initContainers:
      - name: wait-for-postgresql
        image: {{ include "commandcenter.postgresql.image" . | quote }}
        imagePullPolicy: {{ .Values.postgresql.image.pullPolicy }}
        # -U: the pod's user has no passwd entry, and pg_isready refuses to guess one.
        command: ["sh", "-c", "until pg_isready -q -h {{ include "commandcenter.postgresql.fullname" . }} -p 5432 -U {{ .Values.postgresql.username }}; do sleep 2; done"]
        resources:
          requests: {cpu: 10m, memory: 16Mi}
          limits: {memory: 32Mi}
        securityContext:
          {{- toYaml .Values.securityContext | nindent 10 }}
    {{- end }}
    containers:
      - name: commandcenter
        image: {{ include "commandcenter.image" . | quote }}
        imagePullPolicy: {{ .Values.image.pullPolicy }}
        ports:
          - name: http
            containerPort: 8081
          {{- if .Values.s3.enabled }}
          - name: s3
            containerPort: {{ .Values.s3.port }}
          {{- end }}
          {{- if include "commandcenter.replication" . }}
          - name: cluster
            containerPort: {{ .Values.replication.port }}
          {{- end }}
        env:
          {{- with .Values.goMemLimit }}
          - name: GOMEMLIMIT
            value: {{ . | quote }}
          {{- end }}
          {{- with .Values.proxy.http }}
          - name: HTTP_PROXY
            value: {{ . | quote }}
          {{- end }}
          {{- with .Values.proxy.https }}
          - name: HTTPS_PROXY
            value: {{ . | quote }}
          {{- end }}
          {{- with .Values.proxy.noProxy }}
          - name: NO_PROXY
            value: {{ . | quote }}
          {{- end }}
          {{- if .Values.secretKey.existingSecret }}
          - name: COMMANDCENTER_SECRET_KEY
            valueFrom:
              secretKeyRef:
                name: {{ .Values.secretKey.existingSecret }}
                key: {{ .Values.secretKey.key }}
          {{- end }}
          {{- if .Values.database.existingSecret }}
          - name: COMMANDCENTER_DATABASE_URL
            valueFrom:
              secretKeyRef:
                name: {{ .Values.database.existingSecret }}
                key: {{ .Values.database.key }}
          {{- else if include "commandcenter.postgresql" . }}
          - name: COMMANDCENTER_DATABASE_URL
            valueFrom:
              secretKeyRef:
                name: {{ include "commandcenter.postgresql.fullname" . }}
                key: url
          {{- end }}
          {{- if include "commandcenter.replication" . }}
          - name: POD_NAME
            valueFrom:
              fieldRef:
                fieldPath: metadata.name
          # Replication and its port, whatever config.yaml (or config.existingSecret) says.
          - name: COMMANDCENTER_CLUSTER_REPLICATION
            value: "true"
          - name: COMMANDCENTER_CLUSTER_LISTEN
            value: {{ printf ":%v" .Values.replication.port | quote }}
          # Where the other pods reach this one: its name under the headless Service.
          - name: COMMANDCENTER_CLUSTER_ADVERTISE_URL
            value: {{ printf "%s://$(POD_NAME).%s.%s.svc:%v" (ternary "https" "http" (not (empty .Values.replication.tls.secretName))) (include "commandcenter.peerService" .) .Release.Namespace .Values.replication.port | quote }}
          {{- end }}
          {{- with .Values.extraEnv }}
          {{- toYaml . | nindent 10 }}
          {{- end }}
        resources:
          {{- toYaml .Values.resources | nindent 10 }}
        securityContext:
          {{- toYaml .Values.securityContext | nindent 10 }}
        {{- with .Values.startupProbe }}
        startupProbe:
          {{- toYaml . | nindent 10 }}
        {{- end }}
        {{- with include "commandcenter.readinessProbe" . }}
        readinessProbe:
          {{- . | nindent 10 }}
        {{- end }}
        {{- with .Values.livenessProbe }}
        livenessProbe:
          {{- toYaml . | nindent 10 }}
        {{- end }}
        volumeMounts:
          - name: data
            mountPath: /data
          - name: config
            mountPath: /etc/commandcenter
            readOnly: true
          # Temporary files; the root filesystem is read-only. Never a blob store.
          - name: tmp
            mountPath: /tmp
          {{- if and (include "commandcenter.replication" .) .Values.replication.tls.secretName }}
          - name: cluster-tls
            mountPath: {{ include "commandcenter.clusterTLSDir" . }}
            readOnly: true
          {{- end }}
          {{- with .Values.extraVolumeMounts }}
          {{- toYaml . | nindent 10 }}
          {{- end }}
    volumes:
      {{- with include "commandcenter.claim" . }}
      - name: data
        persistentVolumeClaim:
          claimName: {{ . }}
      {{- end }}
      - name: config
        secret:
          secretName: {{ include "commandcenter.configSecret" . }}
          items:
            - key: config.yaml
              path: config.yaml
      - name: tmp
        emptyDir: {}
      {{- if and (include "commandcenter.replication" .) .Values.replication.tls.secretName }}
      - name: cluster-tls
        secret:
          secretName: {{ .Values.replication.tls.secretName }}
      {{- end }}
      {{- with .Values.extraVolumes }}
      {{- toYaml . | nindent 6 }}
      {{- end }}
    {{- with .Values.nodeSelector }}
    nodeSelector:
      {{- toYaml . | nindent 6 }}
    {{- end }}
    {{- with include "commandcenter.affinity" . }}
    affinity:
      {{- . | nindent 6 }}
    {{- end }}
    {{- with .Values.tolerations }}
    tolerations:
      {{- toYaml . | nindent 6 }}
    {{- end }}
{{- end }}

{{/*
readinessProbe. With replication a node keeps serving reads without a write quorum, so the default
path (status/writable, 503 without the quorum) becomes the read readiness /-/api/status/ready: two
pods down must not take the third out of the Service. Another path set in values stays.
*/}}
{{- define "commandcenter.readinessProbe" -}}
{{- with .Values.readinessProbe }}
{{- $p := . }}
{{- if and (include "commandcenter.replication" $) (eq (dig "httpGet" "path" "" .) "/service/rest/v1/status/writable") }}
{{- $p = deepCopy . }}
{{- $_ := set $p.httpGet "path" "/-/api/status/ready" }}
{{- end }}
{{- toYaml $p }}
{{- end }}
{{- end }}
