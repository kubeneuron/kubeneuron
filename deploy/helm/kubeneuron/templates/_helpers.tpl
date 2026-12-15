{{/* SPDX-License-Identifier: Apache-2.0 */}}
{{- define "kubeneuron.labels" -}}
app.kubernetes.io/name: kube-neuron
app.kubernetes.io/component: operator
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- with .Values.additionalLabels }}
{{ toYaml . }}
{{- end }}
{{- end }}

{{- define "kubeneuron.controllerRoleLabels" -}}
app.kubernetes.io/name: kube-neuron
app.kubernetes.io/component: controller
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- with .Values.additionalLabels }}
{{ toYaml . }}
{{- end }}
{{- end }}

{{- define "kubeneuron.roleLabels" -}}
app.kubernetes.io/name: kube-neuron
app.kubernetes.io/component: roles
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- with .Values.additionalLabels }}
{{ toYaml . }}
{{- end }}
{{- end }}

{{- /* The pre-delete check is not the operator: its Pod must not match the
Deployment's selector. */}}
{{- define "kubeneuron.uninstallCheckLabels" -}}
app.kubernetes.io/name: kube-neuron
app.kubernetes.io/component: uninstall-check
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/instance: {{ .Release.Name }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- with .Values.additionalLabels }}
{{ toYaml . }}
{{- end }}
{{- end }}

{{- define "kubeneuron.selectorLabels" -}}
app.kubernetes.io/name: kube-neuron
app.kubernetes.io/component: operator
{{- end }}
