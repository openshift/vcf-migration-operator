#!/bin/bash

set -euo pipefail

DOCKERFILE=bundle.Dockerfile
# Source of the builder stage: a snapshot of bundle.Dockerfile taken before
# operator-sdk regenerates the FROM scratch stage, or the Dockerfile itself when
# run directly. Preserving it verbatim keeps the Konflux-nudged ARG IMG and any
# base-image updates instead of resetting them.
SOURCE=${1:-$DOCKERFILE}

# Use the Makefile's default when the helper is run directly.
VERSION=${VERSION:-$(awk '$1 == "VERSION" && $2 == "?=" { print $3 }' Makefile)}
if [[ -z "$VERSION" ]]; then
    echo "error: VERSION is unset and Makefile has no VERSION ?= value" >&2
    exit 1
fi

# Extract major.minor version for CPE label (e.g., 0.1.0 -> 0.1)
MAJOR_MINOR=$(echo "$VERSION" | sed -E 's/^([0-9]+\.[0-9]+).*/\1/')

# Preserve the builder stage verbatim: the preamble (global ARGs, etc.) plus the "FROM ... AS builder" stage, i.e. everything before "FROM scratch".
builder=$(awk '$0 == "FROM scratch" { exit } { print }' "$SOURCE")
if ! grep -qiE '^FROM[[:space:]].+[[:space:]]AS[[:space:]]+builder[[:space:]]*$' <<<"$builder"; then
    echo "error: $SOURCE has no 'FROM ... AS builder' stage to preserve" >&2
    exit 1
fi

# Reduce the regenerated Dockerfile to the operator-sdk "FROM scratch" stage so the rewrite is idempotent.
base=$(awk '
    FNR == NR {
        if ($0 == "FROM scratch") { start = FNR }
        next
    }
    !start { next }
    FNR < start { next }
    $0 == "# Labels from hack/patch-bundle-dockerfile.sh" { exit }
    /^USER / { next }
    {
        sub(/^COPY --from=builder --chown=1001:0 \/tmp\/bundle\//, "COPY bundle/")
        print
    }
' "$DOCKERFILE" "$DOCKERFILE")

if [[ -z "$base" ]]; then
    echo "error: $DOCKERFILE has no 'FROM scratch' stage to patch" >&2
    exit 1
fi

# Point the COPY directives at the substituted bundle with ownership, and add the runtime user.
base=$(awk '
    /^COPY bundle\// {
        sub(/^COPY bundle\//, "COPY --from=builder --chown=1001:0 /tmp/bundle/")
        print
        copied = 1
        next
    }
    copied && !/^COPY / {
        print "USER 1001:0"
        copied = 0
    }
    { print }
    END { if (copied) print "USER 1001:0" }
' <<<"$base")

# shellcheck disable=SC2016
# shellcheck disable=SC1004
CONTENT='# Labels from hack/patch-bundle-dockerfile.sh
LABEL com.redhat.component="VCF Migration Operator"
LABEL distribution-scope="public"
LABEL name="vcf-migration-operator-tech-preview/vcf-migration-operator-bundle"
LABEL release="'"${VERSION}"'"
LABEL version="'"${VERSION}"'"
LABEL cpe="cpe:/a:redhat:vcf_migration_operator:'"${MAJOR_MINOR}"'::el9"
LABEL url="https://github.com/openshift/vcf-migration-operator"
LABEL vendor="Red Hat, Inc."
LABEL maintainer="AOS-SPLAT@redhat.com"
LABEL description="The VCF Migration Operator automates migrating OpenShift clusters between VMware vCenters \
                   (e.g. VMware Cloud Foundation / VCF), orchestrating infrastructure preparation, multi-site \
                   configuration, machine migration, and source cleanup."
LABEL io.k8s.description="The VCF Migration Operator automates migrating OpenShift clusters between VMware vCenters \
                   (e.g. VMware Cloud Foundation / VCF), orchestrating infrastructure preparation, multi-site \
                   configuration, machine migration, and source cleanup."
LABEL summary="The VCF Migration Operator automates migrating OpenShift clusters between VMware vCenters \
                   (e.g. VMware Cloud Foundation / VCF), orchestrating infrastructure preparation, multi-site \
                   configuration, machine migration, and source cleanup."
LABEL io.k8s.display-name="VCF Migration Operator"
LABEL io.openshift.tags="openshift,operator,vcf,migration,vsphere"'

# Assemble the consolidated Dockerfile: builder stage, operator-sdk stage, Red Hat labels.
{
    printf '%s\n\n' "$builder"
    printf '%s\n\n' "$base"
    printf '%s\n' "$CONTENT"
} >"$DOCKERFILE"
