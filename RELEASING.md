# Releasing Tidewatch

Releases are tag-driven. Pushing a tag `vX.Y.Z` runs `.github/workflows/release.yml`, which:

1. **verify**: checks that the tag (without the `v`) equals `version` and `appVersion` in `charts/tidewatch/Chart.yaml`, then runs `make test` and `make lint`.
2. **image**: builds `linux/amd64` and `linux/arm64`, pushes `ghcr.io/<owner>/tidewatch:X.Y.Z` (and `:latest` for non-prerelease tags) with OCI labels, provenance and an SBOM.
3. **chart**: packages `charts/tidewatch` and pushes it to `oci://ghcr.io/<owner>/charts`.
4. **release**: builds `install.yaml` (image pinned to the new tag), `kubectl-tidewatch` archives for linux/darwin x amd64/arm64, and `checksums.txt`, then creates a **draft** GitHub release with generated notes.

Tags containing a hyphen (for example `v0.2.0-rc.1`) are treated as prereleases: no `:latest` image tag and the draft is marked prerelease.

## Checklist

1. Make sure `main` is green.
2. Bump `version` and `appVersion` in `charts/tidewatch/Chart.yaml` to the new version (both must equal the tag without the `v`).
3. Update `CHANGELOG.md`: move entries from `## [Unreleased]` into a new `## [X.Y.Z] - YYYY-MM-DD` section.
4. Open a PR with these changes and merge it.
5. Optionally run a dry run first (see below).
6. Tag the merge commit and push the tag:
   ```sh
   git checkout main && git pull
   git tag -a vX.Y.Z -m "vX.Y.Z"
   git push origin vX.Y.Z
   ```
7. Watch the **Release** workflow in the Actions tab until all four jobs are green. If `verify` fails on a version mismatch, fix `Chart.yaml`, merge, delete the tag (`git push --delete origin vX.Y.Z`, `git tag -d vX.Y.Z`) and tag again.
8. Open the draft release, review the generated notes (edit them using the changelog), check the assets, and publish it.
9. Verify the published artifacts:
   ```sh
   helm install tidewatch oci://ghcr.io/<owner>/charts/tidewatch --version X.Y.Z \
     -n tidewatch-system --create-namespace
   helm uninstall tidewatch -n tidewatch-system

   kubectl apply -f https://github.com/<owner>/tidewatch/releases/download/vX.Y.Z/install.yaml

   sha256sum -c checksums.txt   # after downloading the assets into one directory
   ```
10. GHCR packages are private on first publish. In the GitHub package settings, make `tidewatch` and `charts/tidewatch` public and linked to this repository.

## Dry run

To check the whole pipeline without publishing anything, open **Actions > Release > Run workflow**, pick a branch, and keep `dry_run` ticked (the default). Everything is built (the image for both architectures, the chart package, `install.yaml`, plugin archives, checksums) but nothing is pushed to GHCR and no release is created. The chart and release assets are attached to the run as workflow artifacts. In a dry run the version is taken from `Chart.yaml`. A non-dry run from a branch is rejected: real releases must come from a tag.
