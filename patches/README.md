# Recorded vendored patches

Some vendored files carry local security patches that `go mod vendor` would
erase. Each patch is stored here and the CI vendor-consistency gate
(`.github/workflows/ci.yml`) re-applies it after `go mod vendor` and before
`git diff --exit-code -- vendor go.mod go.sum`, so the vendored tree must always
equal upstream plus exactly these patches.

## og-rek-bincap.patch

Caps the BINSTRING/BINUNICODE declared length in
`vendor/github.com/lomik/og-rek/ogorek.go` at `MaxBinStringLen` (64 MiB) so an
untrusted length can no longer size an allocation (security audit finding
`vendor/lomik/og-rek:loadBinString-unbounded-grow-from-inner-length`).

To regenerate after editing the vendored file:

    git diff <pristine-merge-base> -- vendor/github.com/lomik/og-rek/ogorek.go \
        > patches/og-rek-bincap.patch

The same fix is filed upstream as lomik/og-rek#1; if it merges there, replace
this patch with a version bump and delete the file.
