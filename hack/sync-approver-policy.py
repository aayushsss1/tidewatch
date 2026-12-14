#!/usr/bin/env python3
"""Generate the chart's approver-identity policy template from config/admission.

Usage: sync-approver-policy.py [output]   (default: the chart template)
`make helm-sync` runs it; CI regenerates it and fails when the committed copy differs.
"""
import pathlib
import sys

root = pathlib.Path(__file__).resolve().parent.parent
src = root / "config" / "admission"
out = pathlib.Path(sys.argv[1]) if len(sys.argv) > 1 else root / "charts/tidewatch/templates/approver-identity-policy.yaml"
NAME = '{{ include "tidewatch.fullname" . }}-approver-identity'
LABELS = "  labels:\n    {{- include \"tidewatch.labels\" . | nindent 4 }}\n"


def convert(text):
    lines = []
    for line in text.splitlines():
        if line == "  name: approver-identity":
            lines.append("  name: " + NAME)
            lines.append(LABELS.rstrip("\n"))
        elif line == "  policyName: approver-identity":
            lines.append("  policyName: " + NAME)
        else:
            lines.append(line)
    return "\n".join(lines).strip("\n") + "\n"


policy = convert((src / "approver-identity-policy.yaml").read_text())
binding = convert((src / "approver-identity-binding.yaml").read_text())
head = (
    "{{- if and .Values.approvals.enforceIdentity (or .Values.approvals.forceRender "
    '(.Capabilities.APIVersions.Has "admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy")) }}\n'
    "# GENERATED from config/admission by hack/sync-approver-policy.py (make helm-sync). Do not edit.\n"
)
out.write_text(head + policy + "---\n" + binding + "{{- end }}\n")
