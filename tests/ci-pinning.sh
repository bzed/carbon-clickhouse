#!/bin/sh
# ci-pinning.sh: every `uses:` ref in .github/workflows must be a full-length
# commit SHA (optionally with a trailing `# vN` comment naming the tag for
# dependabot). Mutable tag refs let a third party change the code that runs
# inside write-token jobs without any change in this repository
# (audit: ci/github-workflows:third-party-actions-by-mutable-major-tag-in-write-token-jobs).
set -eu

cd "$(dirname "$0")/.."

status=0

# every uses: line
while IFS= read -r line; do
    file=${line%%:*}
    ref=$(printf '%s\n' "$line" | sed -n 's/.*uses:[[:space:]]*\([^[:space:]#]*\).*/\1/p')
    [ -n "$ref" ] || continue

    sha=${ref##*@}
    case "$sha" in
        [0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]\
[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]\
[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]\
[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f])
            ;;
        *)
            echo "FAIL $file: '$ref' is not pinned to a full-length commit SHA"
            status=1
            ;;
    esac
done <<EOF
$(grep -rn "uses:" .github/workflows/*.yml)
EOF

if [ "$status" -eq 0 ]; then
    echo "OK: every uses: ref is pinned to a commit SHA"
fi

exit "$status"
