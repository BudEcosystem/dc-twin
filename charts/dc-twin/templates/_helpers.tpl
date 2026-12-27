{{- define "dc-twin.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "dc-twin.fullname" -}}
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

{{- define "dc-twin.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "dc-twin.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "dc-twin.selectorLabels" -}}
app.kubernetes.io/name: {{ include "dc-twin.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "dc-twin.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "dc-twin.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{- define "dc-twin.image" -}}
{{- printf "%s:%s" .Values.image.repository (default .Chart.AppVersion .Values.image.tag) }}
{{- end }}

{{/* The ConfigMap the estate file is mounted from, if any: the user's, or the chart's for estate.file */}}
{{- define "dc-twin.estateConfigMap" -}}
{{- if .Values.estate.existingConfigMap }}
{{- .Values.estate.existingConfigMap }}
{{- else if .Values.estate.file }}
{{- printf "%s-estate" (include "dc-twin.fullname" .) }}
{{- end }}
{{- end }}

{{/* The estate file's path in the container */}}
{{- define "dc-twin.estatePath" -}}
{{- if .Values.estate.existingConfigMap }}
{{- printf "/etc/dctwin/estate/%s" .Values.estate.key }}
{{- else if .Values.estate.file }}
{{- print "/etc/dctwin/estate/estate.yaml" }}
{{- else }}
{{- printf "/opt/dctwin/examples/estates/%s.yaml" (required "set estate.file, estate.existingConfigMap or estate.example" .Values.estate.example) }}
{{- end }}
{{- end }}

{{/* Whether the control API listens beyond the pod's loopback (D54) */}}
{{- define "dc-twin.controlExposed" -}}
{{- if or .Values.control.service.enabled .Values.ingress.enabled }}true{{ end }}
{{- end }}

{{/* The Secret that holds the estate token, and its key */}}
{{- define "dc-twin.tokenSecret" -}}
{{- default (printf "%s-token" (include "dc-twin.fullname" .)) .Values.control.token.existingSecret }}
{{- end }}
{{- define "dc-twin.tokenKey" -}}
{{- if .Values.control.token.existingSecret }}{{ .Values.control.token.key }}{{ else }}token{{ end }}
{{- end }}

{{- define "dc-twin.tap" -}}
{{- if eq .Values.substrate "tap" }}true{{ else if ne .Values.substrate "loopback" }}{{ fail (printf "substrate %q: loopback or tap" .Values.substrate) }}{{ end }}
{{- end }}

{{- define "dc-twin.engineAuthSecret" -}}
{{- if .Values.tap.registryAuthSecret }}{{ .Values.tap.registryAuthSecret }}{{ else if .Values.imagePullSecrets }}{{ (first .Values.imagePullSecrets).name }}{{ end }}
{{- end }}

{{- /* a word for the engine's shell, quoted: any value, single quotes included */ -}}
{{- define "dc-twin.shq" -}}
'{{ replace "'" "'\\''" (toString .) }}'
{{- end }}

{{/* The event log's size, from the volume it shares with the rest of the state directory: half of
state.sizeLimit, at most dctwin's own 2 GiB, in 8 segments. The log goes over its size by up to
one segment before the oldest is removed. Empty where the volume has no limit (unset, or 0). */}}
{{- define "dc-twin.logArgs" -}}
{{- $q := toString (default "0" .Values.state.sizeLimit) }}
{{- $n := regexFind "^([0-9]+[.]?[0-9]*|[.][0-9]+)([eE][-+]?[0-9]+)?" $q }}
{{- $units := dict "" 1.0 "m" 0.001 "k" 1e3 "M" 1e6 "G" 1e9 "T" 1e12 "P" 1e15 "E" 1e18 "Ki" 1024.0 "Mi" 1048576.0 "Gi" 1073741824.0 "Ti" 1099511627776.0 "Pi" 1125899906842624.0 "Ei" 1152921504606846976.0 }}
{{- $unit := trimPrefix $n $q }}
{{- if or (not $n) (not (hasKey $units $unit)) }}{{ fail (printf "state.sizeLimit %q: not a size (e.g. 2Gi, 500Mi)" $q) }}{{ end }}
{{- $volume := mulf (float64 $n) (get $units $unit) }}
{{- if gt $volume 0.0 }}
{{- $log := int64 (minf (divf $volume 2.0) 2147483648.0) }}
{{- if lt $log 1048576 }}{{ fail (printf "state.sizeLimit %q: too small for the twin's state (e.g. 2Gi, 500Mi)" $q) }}{{ end -}}
- --log-max={{ $log }}
- --log-segment={{ div $log 8 }}
{{- end }}
{{- end }}
