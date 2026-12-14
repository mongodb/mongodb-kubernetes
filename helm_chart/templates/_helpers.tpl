{{/* vim: set filetype=mustache: */}}

{{/*
    Define the namespace in which the operator deployment will be running.
    This can be used to override the installation of the operator in the same namespace as the helm release
*/}}
{{- define "mongodb-kubernetes-operator.namespace" -}}
{{- if .Values.operator.namespace -}}
{{- .Values.operator.namespace -}}
{{- else -}}
{{- .Release.Namespace -}}
{{- end -}}
{{- end -}}

{{/*
    Name shared by a member-mode Role/ClusterRole and its binding: mck:member:<purpose>:<operator namespace>.
    Colons can't appear in namespaces, so the fields can't be confused with each other.
    Expects a dict with the root context ("ctx") and the "purpose".
*/}}
{{- define "mongodb-kubernetes-operator.rbacName" -}}
{{- printf "mck:member:%s:%s" .purpose (include "mongodb-kubernetes-operator.namespace" .ctx) -}}
{{- end -}}
