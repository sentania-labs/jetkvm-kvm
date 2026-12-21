# Self-hosted build of the JetKVM app

This fork builds the JetKVM device app from upstream `dev` plus the upstream
pull requests named in `overlay-prs.txt`, until upstream ships them. It holds
no code of its own: the only additions are `overlay-prs.txt`, `SELFHOST.md`
and `.github/workflows/overlay.yml`, so syncing `selfhost` with upstream never
conflicts.

## What is built

The workflow (daily and on manual dispatch) fetches upstream `dev`, merges
each listed PR head in order, and builds what `./dev_deploy.sh -i` installs
(`make build_release`). A release `release/<version>` is published with:

- `jetkvm_app` and `jetkvm_app.sha256`
- `jetkvm-cloud-ui-<version>.tar.gz` and its `.sha256`: the cloud UI for that
  version, built from the same merged tree (`scripts/build_cloud_ui.sh`)

A merge conflict, a PR that vanished or already merged upstream, or a failed
build fails the run and publishes nothing. If upstream `dev` and every PR head
are unchanged since the last release, nothing is published. On pull requests
the workflow builds without publishing.

## Version

`<Makefile VERSION>-dev<UTC yyyymmddHHMM>`, for example `0.5.13-dev202612211200`.
By semver rules a prerelease is lower than the release it precedes, so the
official release of that version (and anything newer) still wins on update.

## Installing

Copy `jetkvm_app` to the device as `/userdata/jetkvm/jetkvm_app.update` and
reboot, as `dev_deploy.sh -i` does. Check the SHA-256 first.

## Retiring this fork

When upstream has merged the PRs, remove their lines from `overlay-prs.txt`.
When the list is empty and you no longer need a build of `dev`, delete the
three files above and use official releases.
