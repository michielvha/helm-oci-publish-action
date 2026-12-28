# Helm CD

Use the [CD entry point](action.yml) from a tagged workflow. Download the
checked bundle from the Helm CI job and pass its archive checksum separately.
The archive must match the stable tag version. The action verifies the checksum
before it contacts the registry.

The publishing step resolves the OCI manifest by digest and checks that its
Helm layer matches the checked archive. A retry reuses an existing version with
the same bytes. An existing version with different bytes stops the release.

Cosign signs the OCI digest and verifies the GitHub workflow identity and the
source repository, ref and commit. The action can also register provenance for
the digest and archive with GitHub. It attaches the archive, OCI digest and
release checksums to a GitHub Release. It uses GitHub credentials for GHCR and a
named registry credential for authenticated custom registries.

Grant the release job `contents: write`, `packages: write` and
`id-token: write`. Add `attestations: write` when enabling GitHub provenance.
Use a public repository or an eligible private repository. The Go tests cover
tag and checksum guards. The [registry workflow](../.github/workflows/test-cd.yml)
uses a disposable registry to test delivery and retries.
