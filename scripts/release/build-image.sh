#!/usr/bin/env bash
set -euo pipefail

if (( $# < 1 || $# > 2 )) || [[ -z $1 || ( $# == 2 && $2 != --push ) ]]; then
    echo "Usage: $0 <git-ref> [--push]" >&2
    exit 2
fi
: "${WANMO_REGISTRY:?Set WANMO_REGISTRY to the registry namespace}"

cd "$(dirname "$0")/../.."
ref=$1
git check-ref-format "refs/heads/$ref" || { echo "Invalid git ref" >&2; exit 2; }

# A branch starting with v is still a development build.
if [[ $ref == v* ]]; then
    tag=$(git ls-remote --refs origin "refs/tags/$ref")
    if [[ -n $tag ]]; then
        ref="refs/tags/$ref"
    fi
fi
git fetch --no-tags origin -- "$ref"
revision=$(git rev-parse --verify 'FETCH_HEAD^{commit}')
version="dev-${revision:0:7}"
if [[ $ref == refs/tags/v* ]]; then
    version=${ref#refs/tags/}
fi
image="${WANMO_REGISTRY%/}/gateway:$version"

context=$(mktemp -d)
trap 'rm -rf -- "$context"' EXIT
git archive --format=tar "$revision" | tar -x -C "$context"
[[ -f $context/VERSION && ! -L $context/VERSION ]] || { echo "Invalid VERSION file" >&2; exit 1; }
printf '%s\n' "$version" > "$context/VERSION"

docker buildx build --load \
    --platform linux/amd64 --tag "$image" \
    --label "org.opencontainers.image.revision=$revision" \
    --label "org.opencontainers.image.version=$version" "$context"

format='{{.Os}}/{{.Architecture}} {{index .Config.Labels "org.opencontainers.image.revision"}} {{index .Config.Labels "org.opencontainers.image.version"}}'
actual=$(docker image inspect --format "$format" "$image")
if [[ $actual != "linux/amd64 $revision $version" ]]; then
    echo "Unexpected platform or revision labels for $image" >&2
    exit 1
fi
echo "Built $image ($revision)"
if [[ ${2:-} == --push ]]; then
    if [[ $version == v* ]]; then
        # Only an explicit missing manifest allows a release push.
        if result=$(docker buildx imagetools inspect --raw "$image" 2>&1 >/dev/null); then
            echo "Refusing to overwrite $image" >&2
            exit 1
        elif [[ $result != *"$image: not found" && $result != *"MANIFEST_UNKNOWN"* ]]; then
            echo "Cannot verify whether $image exists, refusing to push" >&2
            exit 1
        fi
    fi
    docker push "$image"
fi
