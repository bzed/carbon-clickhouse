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
  `MaxMemoEntries` (1<<23 entries) and `MaxOpsPerMessage` (5<<22 opcodes),
  checked in the `Decode` loop, so a run of one-byte NONE/MEMOIZE opcodes inside
  a legal 64 MiB frame can no longer build a multi-GiB stack or memo (security
  audit finding
  `vendor/lomik/og-rek:decoder-push/memoize-unbounded-amplification-within-frame-cap`).
  The memo cap and opcode cap are sized so every legitimate graphite pickle up
  to the full 64 MiB frame still decodes (a real point costs ~8 opcodes and ~3
  memo entries).
- Replaces the string-keyed memo map (a fresh `strconv.Itoa` key per entry,
  ~90 bytes an entry) by `memoTable`: a slice for the dense MEMOIZE/BINPUT case
  (16 bytes an entry) with map fallbacks, keeping PUT/GET/BINPUT/BINGET/
  LONG_BINPUT/LONG_BINGET key semantics exactly. That is what makes the high
  memo cap affordable.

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
