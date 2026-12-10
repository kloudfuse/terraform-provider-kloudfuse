# Releasing

Releases are built by GoReleaser (`.goreleaser.yml`) in the Release workflow
(`.github/workflows/release.yml`) when a `v*` tag is pushed. The workflow
creates a **draft** GitHub release; a person checks it and publishes it.

## Before the first release

- The release job runs in the `release` environment and gets the signing key.
  GitHub creates that environment unprotected on first use, so a repository
  admin should add required reviewers to it, or a tag ruleset for `v*`, so
  that a tag pushed on an arbitrary commit can't produce a signed release.
- The repository secrets `GPG_PRIVATE_KEY` (ASCII-armored) and `PASSPHRASE`
  must be set. See [Signing key](#signing-key).

## Cutting a release

1. **Update `CHANGELOG.md`** in a pull request: a `## X.Y.Z (Month D, YYYY)`
   header dated the day the tag will be pushed, the minimum Kloudfuse release
   if it changed, and an entry for every user-visible change. Merge it and
   wait for the Tests workflow on `main` to pass.
2. **Tag the merge commit and push the tag:**
   ```sh
   git fetch origin
   git log --oneline -1 origin/main   # the CHANGELOG merge commit
   git tag vX.Y.Z origin/main
   git push origin vX.Y.Z
   ```
   Versions follow semver. The tag must start with `v`.
3. **Watch the Release workflow:**
   ```sh
   gh run list --workflow Release --limit 1
   gh run watch <run-id> --exit-status
   ```
   If the `release` environment requires reviewers, approve the run first.
4. **Check the draft** (`gh release view vX.Y.Z`). It must be titled `vX.Y.Z`
   with no "UNSIGNED" in the title, and carry:
   - `terraform-provider-kloudfuse_X.Y.Z_<os>_<arch>.zip`, one per platform
   - `terraform-provider-kloudfuse_X.Y.Z_SHA256SUMS`
   - `terraform-provider-kloudfuse_X.Y.Z_SHA256SUMS.sig`
   - `terraform-provider-kloudfuse_X.Y.Z_manifest.json`
5. **Verify the signature and checksums** in an empty directory, with a
   throwaway keyring:
   ```sh
   dir=$(mktemp -d) && cd "$dir"
   gh release download vX.Y.Z -R kloudfuse/terraform-provider-kloudfuse
   export GNUPGHOME=$(mktemp -d)
   gpg --import <repo>/release-signing-key.asc
   gpg --verify terraform-provider-kloudfuse_X.Y.Z_SHA256SUMS.sig \
                terraform-provider-kloudfuse_X.Y.Z_SHA256SUMS
   shasum -a 256 -c terraform-provider-kloudfuse_X.Y.Z_SHA256SUMS
   ```
   `gpg` must report a good signature from fingerprint
   `F1DBBB8D16E312C7BFE572E76307D7FA97371106`.
6. **Publish the draft** in the GitHub UI (or `gh release edit vX.Y.Z --draft=false`).
   Paste the version's CHANGELOG section into the notes if they're empty.

## When something goes wrong

- **The workflow failed, or the draft is wrong, and the tag points at the
  right commit:** fix the cause (for example a missing secret) and re-run the
  workflow for the tag. It replaces the existing draft.
- **The tag points at the wrong commit, and the release isn't published:**
  delete the draft and the tag, then tag again:
  ```sh
  gh release delete vX.Y.Z --yes
  git push origin :refs/tags/vX.Y.Z && git tag -d vX.Y.Z
  ```
- **The release is already published:** don't move or reuse the tag; users
  and caches may already have it. Fix forward with the next patch version.
- **"GPG_PRIVATE_KEY is not set":** the secrets are missing. Only for a test
  build, the repository variable `ALLOW_UNSIGNED_RELEASE=true` builds an
  unsigned draft, titled UNSIGNED; never publish that one.

## Signing key

- Identity "Kloudfuse Terraform Provider", RSA 4096, sign-only, no expiry.
- Fingerprint `F1DBBB8D16E312C7BFE572E76307D7FA97371106`. The public key is
  [`release-signing-key.asc`](release-signing-key.asc); it's what users, or a
  registry, verify releases against.
- The private key, its passphrase and its revocation certificate are kept
  offline by the release owners, outside GitHub. GitHub secrets can't be read
  back, so that backup is the only copy.

### Rotating the key

1. Generate a new sign-only key, and export it ASCII-armored together with
   its revocation certificate. Keep both with the existing backup.
2. Update the secrets, piping from files so nothing lands in shell history:
   ```sh
   gh secret set GPG_PRIVATE_KEY < private.asc
   gh secret set PASSPHRASE < passphrase.txt
   ```
3. Replace `release-signing-key.asc` and the fingerprint in this file and the
   README, and note the new fingerprint in the next CHANGELOG entry.
4. If the provider is on a registry, add the new public key there before the
   next release.

### If the key is compromised

Import and publish the revocation certificate (`gpg --import <fpr>.rev`,
then export the revoked public key into `release-signing-key.asc`), delete
the repository secrets, rotate as above, and say in the next release's notes
which releases were signed with the revoked key.
