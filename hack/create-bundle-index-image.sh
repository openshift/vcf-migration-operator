#!/usr/bin/env bash

set -euo pipefail

# Run from the project root.
if (( $# < 2 )); then
    echo "Usage: $0 <registry-namespace> <version> [container-tool [tool-args...]]" >&2
    exit 1
fi

read -r registry <<< "$1"
registry=${registry%/}
version=$2
shift 2
if [[ -z $registry || -z $version ]]; then
    echo "REGISTRY and VERSION are required (e.g. REGISTRY=quay.io/my-team VERSION=0.1.0)" >&2
    exit 1
fi
if (( $# == 0 )); then
    set -- podman
fi
container_tool=("$@")

package=vcf-migration-operator
image_tag_base=${IMAGE_TAG_BASE:-$registry/$package}
operator_image=${IMG:-$image_tag_base:v$version}
bundle_image=${BUNDLE_IMG:-$image_tag_base-bundle:v$version}
catalog_image=${CATALOG_IMG:-$image_tag_base-catalog:v$version}
default_channel=${DEFAULT_CHANNEL:-dev-preview}
IFS=, read -r -a channels <<< "${CHANNELS:-$default_channel}"

make_command=${MAKE_COMMAND:-make}
localbin=${LOCALBIN:-bin}
if [[ $localbin != /* ]]; then
    localbin="$PWD/$localbin"
fi
opm=${OPM:-$(command -v opm || printf '%s/opm' "$localbin")}
if ! command -v "$opm" >/dev/null; then
    "$make_command" opm LOCALBIN="$localbin" OPM="$opm"
fi

"${container_tool[@]}" build -t "$operator_image" .
"${container_tool[@]}" push "$operator_image"

workdir=$(mktemp -d)
trap 'rm -rf "$workdir"' EXIT

# Generate from the working sources without rewriting the checked-in bundle
# or manager image. Give the image builder only the resulting bundle artifacts.
source_dir="$workdir/source"
bundle_dir="$workdir/bundle-image"
mkdir -p "$source_dir/hack" "$bundle_dir"
cp -R api assets bundle bundle.Dockerfile cmd config internal test vendor Makefile PROJECT go.mod go.sum tools.go "$source_dir/"
cp hack/patch-bundle-dockerfile.sh "$source_dir/hack/"
bundle_args=(VERSION="$version" LOCALBIN="$localbin")
if [[ ${OPERATOR_SDK:-} == */* && $OPERATOR_SDK != /* ]]; then
    bundle_args+=(OPERATOR_SDK="$PWD/$OPERATOR_SDK")
fi
"$make_command" -C "$source_dir" bundle "${bundle_args[@]}"
mv "$source_dir/bundle" "$source_dir/bundle.Dockerfile" "$bundle_dir/"
"${container_tool[@]}" build --build-arg IMG="$operator_image" -f "$bundle_dir/bundle.Dockerfile" -t "$bundle_image" "$bundle_dir"
"${container_tool[@]}" push "$bundle_image"

catalog_dir="$workdir/catalog"
mkdir "$catalog_dir"

"$opm" init "$package" --default-channel "$default_channel" -o yaml > "$catalog_dir/package.yaml"
for channel in "${channels[@]}"; do
    cat <<EOF
---
schema: olm.channel
package: $package
name: "$channel"
entries:
  - name: $package.v$version
EOF
done > "$catalog_dir/channels.yaml"
"$opm" render "$bundle_image" -o yaml > "$catalog_dir/bundle.yaml"
"$opm" validate "$catalog_dir"
"$opm" generate dockerfile "$catalog_dir"

"${container_tool[@]}" build -f "$workdir/catalog.Dockerfile" -t "$catalog_image" "$workdir"
"${container_tool[@]}" push "$catalog_image"

cat <<EOF

Images pushed:
  Operator: $operator_image
  Bundle:   $bundle_image
  Catalog:  $catalog_image

To install the operator, run on your target OpenShift cluster:

oc apply -f - <<'MANIFESTS'
apiVersion: v1
kind: Namespace
metadata:
  name: openshift-vcf-migration
---
apiVersion: operators.coreos.com/v1alpha1
kind: CatalogSource
metadata:
  name: $package
  namespace: openshift-marketplace
spec:
  sourceType: grpc
  image: $catalog_image
  displayName: VCF Migration Operator
---
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: $package
  namespace: openshift-vcf-migration
spec: {}
---
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: $package
  namespace: openshift-vcf-migration
spec:
  channel: "$default_channel"
  name: $package
  source: $package
  sourceNamespace: openshift-marketplace
MANIFESTS
EOF
