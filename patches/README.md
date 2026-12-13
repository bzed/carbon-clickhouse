# Recorded vendored patches

Some vendored files carry local security patches that `go mod vendor` would
erase. Each patch is stored here and the CI vendor-consistency gate
(`.github/workflows/ci.yml`) re-applies it after `go mod vendor` and before
`git diff --exit-code -- vendor go.mod go.sum`, so the vendored tree must always
equal upstream plus exactly these patches.

## og-rek-bincap.patch

All local changes to `vendor/github.com/lomik/og-rek/ogorek.go`, in one patch:

- Caps the BINSTRING/BINUNICODE declared length at `MaxBinStringLen` (64 MiB) so
  an untrusted length can no longer size an allocation, and pre-allocates at
  most `binStringGrowChunk` of it (security audit finding
  `vendor/lomik/og-rek:loadBinString-unbounded-grow-from-inner-length`).
- Caps the decoder's per-message working set at `MaxStackDepth` (1<<16 items),
  `MaxMemoEntries` (1<<20 entries, ~21 MiB of dense legitimate payload) and
  `MaxOpsPerMessage` (1<<22 opcodes),
  checked in the `Decode` loop, so a run of one-byte NONE/MEMOIZE opcodes inside
  a legal 64 MiB frame can no longer build a multi-GiB stack or memo (security
  audit finding
  `vendor/lomik/og-rek:decoder-push/memoize-unbounded-amplification-within-frame-cap`).

To regenerate after editing the vendored file (305e6ad is the pristine
upstream blob of the file, as of the vendored version):

    git diff 305e6ad -- vendor/github.com/lomik/og-rek/ogorek.go \
        > patches/og-rek-bincap.patch

Verify the pair before committing — note `HEAD`, because
`git checkout master -- <path>` also updates the index, and a plain
`git diff --exit-code` would then compare the worktree against the pristine
index and report success for a FAILED apply:

    git checkout master -- vendor/github.com/lomik/og-rek/ogorek.go
    git apply patches/og-rek-bincap.patch
    git diff --exit-code HEAD -- vendor/github.com/lomik/og-rek/ogorek.go

The last command must print nothing: the patch has to reproduce the vendored
file byte for byte.

The same fixes are filed upstream as lomik/og-rek#1; if they merge there,
replace this patch with a version bump and delete the file.
