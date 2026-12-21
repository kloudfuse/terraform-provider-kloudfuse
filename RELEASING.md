# Releasing

Releases are built by GoReleaser (`.goreleaser.yml`) in the Release workflow
(`.github/workflows/release.yml`) when a `v*` tag is pushed. The workflow
creates a **draft** GitHub release; a person checks it and publishes it.

## Before the first release

- The release job runs in the `release` environment and gets the signing key.
  The environment requires a reviewer's approval (currently `harold-kfuse` or
  `ashishkf`; Settings > Environments > `release`), so a tag pushed on an
  arbitrary commit can't produce a signed release without someone approving
  the run. Keep it that way; if the environment is ever recreated, add the
  reviewers back before the next tag.
- The signing secrets `GPG_PRIVATE_KEY` (ASCII-armored) and `PASSPHRASE`
  must be **secrets of the `release` environment**, not repository secrets.
  Repository secrets are readable by any workflow, including one a tagged
  commit edits to drop `environment: release`, which would skip the
  environment's reviewers. Environment secrets are only handed to a job that
  runs in that environment, after its protection rules pass:
  ```sh
  gh api -X PUT repos/kloudfuse/terraform-provider-kloudfuse/environments/release
  gh secret set GPG_PRIVATE_KEY --env release < private.asc
  gh secret set PASSPHRASE --env release < passphrase.txt
  gh secret delete GPG_PRIVATE_KEY   # remove any repository-scoped copies
  gh secret delete PASSPHRASE
  ```
  The workflow needs no change: it reads `secrets.GPG_PRIVATE_KEY`, which
  resolves to the environment's secret. See [Signing key](#signing-key).

## Cutting a release

1. **Update `CHANGELOG.md`** in a pull request: a `## X.Y.Z (Month D, YYYY)`
   header dated the day the tag will be pushed, the minimum Kloudfuse release
   if it changed, and an entry for every user-visible change. Merge it and
   wait for the Tests workflow to pass on its merge commit.
2. **Tag that exact merge commit and push the tag.** Tag the SHA, not
   `origin/main`: a pull request merged after the CHANGELOG one would
   otherwise ship in the release without a changelog entry.
   ```sh
   git fetch origin
   sha=$(gh pr view <changelog-pr> --json mergeCommit --jq .mergeCommit.oid)
   git log --oneline "$sha"..origin/main   # commits after it are left out
   git tag vX.Y.Z "$sha"
   git push origin vX.Y.Z
   ```
   If something merged after it that belongs in this release, update the
   CHANGELOG again and tag that merge commit instead. Versions follow semver;
   the tag must start with `v`.
3. **Watch the Release workflow:**
   ```sh
   gh run list --workflow Release --limit 1
   gh run watch <run-id> --exit-status
   ```
   The run waits for a `release` environment reviewer to approve it
   (the run page shows "Review deployments"), then builds and signs.
4. **Check the draft** (`gh release view vX.Y.Z`). It must be titled `vX.Y.Z`
   with no "UNSIGNED" in the title, and carry:
   - `terraform-provider-kloudfuse_X.Y.Z_<os>_<arch>.zip`, one per platform
   - `kloudfuse-tf-export_X.Y.Z_<os>_<arch>.zip`, the exporter, for Linux,
     macOS and Windows on amd64 and arm64. They're listed in the same
     `SHA256SUMS`, which the Registry ignores beyond the provider's zips.
   - `terraform-provider-kloudfuse_X.Y.Z_SHA256SUMS`
   - `terraform-provider-kloudfuse_X.Y.Z_SHA256SUMS.sig`
   - `terraform-provider-kloudfuse_X.Y.Z_manifest.json`
5. **Verify the signature and checksums** in an empty directory, with a
   throwaway keyring:
   ```sh
   dir=$(mktemp -d) && cd "$dir"
   gh release download vX.Y.Z -R kloudfuse/terraform-provider-kloudfuse
   export GNUPGHOME=$(mktemp -d)
   gpg --import <repo>/signing-keys/F1DBBB8D16E312C7BFE572E76307D7FA97371106.asc
   gpg --verify terraform-provider-kloudfuse_X.Y.Z_SHA256SUMS.sig \
                terraform-provider-kloudfuse_X.Y.Z_SHA256SUMS
   shasum -a 256 -c terraform-provider-kloudfuse_X.Y.Z_SHA256SUMS
   ```
   `gpg` must report a good signature from fingerprint
   `F1DBBB8D16E312C7BFE572E76307D7FA97371106`.
6. **Publish the draft** in the GitHub UI (or `gh release edit vX.Y.Z --draft=false`).
   Paste the version's CHANGELOG section into the notes if they're empty.

## When something goes wrong

- **The run failed for a reason outside the repository** (a missing or wrong
  secret, an unapproved environment, a transient error): fix that and re-run
  the workflow for the tag. It replaces the existing draft.
- **The draft is wrong because of something in the repository** (the
  workflow, `.goreleaser.yml`, the manifest, the code), **or the tag points
  at the wrong commit, and the release isn't published:** a re-run builds the
  same tagged commit again, so it can't pick up a fix. Delete the draft and
  the tag, merge the fix, and tag the corrected commit:
  ```sh
  gh release delete vX.Y.Z --yes
  git push origin :refs/tags/vX.Y.Z && git tag -d vX.Y.Z
  ```
- **The release is already published:** don't move or reuse the tag; users
  and caches may already have it. Fix forward with the next patch version.
  The one exception is a release no one outside Kloudfuse can have, because
  the repository is private and the provider isn't on a registry yet (v1.0.0
  before the public launch). That release may be re-tagged on a later commit:
  update its CHANGELOG entry in place, then delete the release and the tag,
  and tag and release again as in [Cutting a release](#cutting-a-release):
  ```sh
  gh release delete vX.Y.Z --yes
  git push origin :refs/tags/vX.Y.Z && git tag -d vX.Y.Z
  ```
  The new build has different checksums, so anyone who ran `terraform init`
  against the old one runs `terraform init -upgrade` to refresh
  `.terraform.lock.hcl`.
- **"GPG_PRIVATE_KEY is not set":** the secrets are missing. Only for a test
  build, the repository variable `ALLOW_UNSIGNED_RELEASE=true` builds an
  unsigned draft, titled UNSIGNED; never publish that one.

## Signing key

- Identity "Kloudfuse Terraform Provider", RSA 4096, sign-only, no expiry.
- Public keys live in [`signing-keys/`](signing-keys), one file per key,
  named by fingerprint; they're what users, or a registry, verify releases
  against. Keys are never removed from there, so older releases stay
  verifiable and a revoked key keeps its revocation:

  | Fingerprint | Status | Signs releases |
  |---|---|---|
  | `F1DBBB8D16E312C7BFE572E76307D7FA97371106` | current | v1.0.0 and later |
- The private key, its passphrase and its revocation certificate are kept
  offline by the release owners, outside GitHub. GitHub secrets can't be read
  back, so that backup is the only copy.

### Rotating the key

1. Generate a new sign-only key, and export it ASCII-armored together with
   its revocation certificate. Keep both with the existing backup.
2. Update the `release` environment's secrets, piping from files so nothing
   lands in shell history:
   ```sh
   gh secret set GPG_PRIVATE_KEY --env release < private.asc
   gh secret set PASSPHRASE --env release < passphrase.txt
   ```
3. Add the new public key as `signing-keys/<fingerprint>.asc` (keep the old
   file), update the table above (the old key's last release, the new key's
   first), the fingerprint in the README and in step 5, and note the new
   fingerprint in the next CHANGELOG entry.
4. If the provider is on a registry, add the new public key there before the
   next release.

### If the key is compromised

Import the revocation certificate (`gpg --import <fpr>.rev`) and export the
revoked public key over its own `signing-keys/<fpr>.asc`, so the file carries
the revocation; mark it revoked in the table. Delete the `release`
environment's signing secrets, rotate as above, and say in the next release's
notes which releases were signed with the revoked key.
