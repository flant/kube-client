#!/usr/bin/env bash
set -euo pipefail

test_dir=$(mktemp -d)
cluster=$(printf 'kube-client-cbor-%s' "${test_dir##*.}" | tr '[:upper:]' '[:lower:]')

cleanup() {
  kind delete cluster --name "$cluster" --kubeconfig "$test_dir/kubeconfig" || true
  rm -rf -- "$test_dir"
}
trap cleanup EXIT

# Images published for kind v0.33.0.
images=(
  "kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0"
  "kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed"
)

for image in "${images[@]}"; do
  for enabled in false true; do
    cat > "$test_dir/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
featureGates:
  CBORServingAndStorage: $enabled
EOF

    kind create cluster --name "$cluster" --image "$image" \
      --config "$test_dir/kind.yaml" --kubeconfig "$test_dir/kubeconfig" --wait 120s

    KUBE_CLIENT_CBOR_TEST_ENABLED="$enabled" \
      KUBE_CLIENT_CBOR_TEST_KUBECONFIG="$test_dir/kubeconfig" \
      go test ./client -run '^TestCBORIntegration$' -count=1 -v

    kind delete cluster --name "$cluster" --kubeconfig "$test_dir/kubeconfig"
  done
done
