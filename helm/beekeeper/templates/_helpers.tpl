{{/*
The name of every object: the release's.
*/}}
{{- define "beekeeper.name" -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
The chart label. A label value is at most 63 characters and begins and ends
alphanumeric: the cut of a long version (a branch build's
<version>-dev.<branch>.<date>.<time>.<sha>, or the <version>+<digest>
helm-controller installs) can land on any run of ".", "_" and "-".
*/}}
{{- define "beekeeper.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimAll "-._" }}
{{- end }}

{{- define "beekeeper.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end }}

{{- define "beekeeper.labels" -}}
helm.sh/chart: {{ include "beekeeper.chart" . }}
{{ include "beekeeper.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
application.giantswarm.io/team: {{ index .Chart.Annotations "io.giantswarm.application.team" | quote }}
{{- end }}

{{/* Native NetworkPolicy peers match both the namespace and the pod labels. */}}
{{- define "beekeeper.networkPeer" -}}
namespaceSelector:
  matchLabels:
    kubernetes.io/metadata.name: {{ .namespace | quote }}
podSelector:
  matchLabels:
    {{- toYaml .podLabels | nindent 4 }}
{{- end }}

{{/* Cilium's namespace identity and pod labels belong to the same endpoint. */}}
{{- define "beekeeper.ciliumPeer" -}}
matchLabels:
  {{- range $key, $value := .podLabels }}
  {{ printf "k8s:%s" $key | quote }}: {{ $value | quote }}
  {{- end }}
matchExpressions:
- key: k8s:io.kubernetes.pod.namespace
  operator: In
  values: [{{ .namespace | quote }}]
{{- end }}
