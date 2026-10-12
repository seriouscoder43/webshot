#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 4 ]]; then
  echo 'Usage: deploy/publish-images.sh AMD64_BUNDLE ARM64_BUNDLE REGISTRY_PREFIX OUTPUT_VALUES' >&2
  exit 2
fi
amd64_bundle=$1
arm64_bundle=$2
registry_prefix=${3%/}
output_values=$4
images=(webshotd captured egressd migrate verify-isolation prepare-node)

# Validate the complete native image set before publishing any image.
for arch in amd64 arm64; do
  bundle=$amd64_bundle
  if [[ $arch == arm64 ]]; then
    bundle=$arm64_bundle
  fi
  for image in "${images[@]}"; do
    skopeo inspect --config "docker-archive:$bundle/$image.tar.gz" |
      jq -e --arg arch "$arch" '.os == "linux" and .architecture == $arch' >/dev/null
  done
done

mkdir -p "$(dirname "$output_values")"
work=$(mktemp -d "$(dirname "$output_values")/.webshot-publication.XXXXXX")
trap 'rm -rf "$work"' EXIT
printf '{"images":{}}\n' > "$work/values.json"
for image in "${images[@]}"; do
  references=()
  digests=()
  for arch in amd64 arm64; do
    bundle=$amd64_bundle
    if [[ $arch == arm64 ]]; then
      bundle=$arm64_bundle
    fi
    archive="$bundle/$image.tar.gz"
    archive_hash=$(sha256sum "$archive")
    archive_hash=${archive_hash%% *}
    target="$registry_prefix/$image:$arch-$archive_hash"
    skopeo copy --digestfile "$work/native.digest" "docker-archive:$archive" "docker://$target"
    digest=$(cat "$work/native.digest")
    jq -en --arg digest "$digest" '$digest | test("^sha256:[a-f0-9]{64}$")' >/dev/null
    references+=("$registry_prefix/$image@$digest")
    digests+=("$digest")
  done
  index_hash=$(printf '%s\n' "${digests[@]}" | sha256sum)
  index_hash=${index_hash%% *}
  reference=$(crane index append -m "${references[0]}" -m "${references[1]}" -t "$registry_prefix/$image:multi-$index_hash")
  # Inspect the immutable result, including the exact child manifest identities.
  crane manifest "$reference" > "$work/index.json"
  jq -e --arg amd64 "${digests[0]}" --arg arm64 "${digests[1]}" '
    .manifests | length == 2 and
    any(.[]; .platform.os == "linux" and .platform.architecture == "amd64" and .digest == $amd64) and
    any(.[]; .platform.os == "linux" and .platform.architecture == "arm64" and .digest == $arm64)
  ' "$work/index.json" >/dev/null
  jq --arg name "$image" --arg reference "$reference" '.images[$name] = $reference' "$work/values.json" > "$work/next.json"
  mv "$work/next.json" "$work/values.json"
done
mv "$work/values.json" "$output_values"
