---
title: "Release preparation"
description: "For maintainers: build, check and publish a release."
---

Releases provide CLI archives, matching machine bundles and build attestations. A version-tag push builds and checks the artifacts and creates a draft release; publication is a separate maintainer action. The [release notes](changelog.md) list every release and the current limitations.

## Artifacts

The release workflow builds static CLI binaries for Linux, macOS, and Windows, each for amd64 and arm64. The amd64 Linux machine bundle includes `hutchd`, `hutch-guest`, the guest kernel, and terminfo. ARM clients can use an x86_64 machine; the daemon's arm64 runtime is not implemented yet and no arm64 machine bundle is released. Setup downloads the machine bundle matching the CLI version; it also carries the digest of the [default image](reference/recipe.md#the-default-image), which setup pulls from `ghcr.io/mouizahmed/hutch-default`.

Run a build rehearsal with the release workflow's manual dispatch and an explicit version. It uploads workflow artifacts without creating a release, and pushes the default image tagged `rehearsal`, so that its first box comes from the registry as a release's does. A tagged release's image has the version as its tag. Local builds without an image digest have machines build the image:

```sh
scripts/release-machine.sh v0.1.0-rc.1 amd64 dist/release
MACHINE_SHA256=amd64=$(sha256sum dist/release/hutch-machine_v0.1.0-rc.1_linux_amd64.tar.gz | cut -d' ' -f1) \
  scripts/release-clients.sh v0.1.0-rc.1 dist/release
```

The CLI carries its machine bundle's SHA-256, so setup trusts the bundle through the CLI you installed rather than a checksum file downloaded beside it.

Machine builds require Docker on x86_64 Linux.

### Making the default image public, once

GitHub may make a new package private even though the repository is public. The first run, which should be a rehearsal, then stops in its `image` job at "Anyone can pull it". Open the [package's settings](https://github.com/users/mouizahmed/packages/container/hutch-default/settings) as its owner and, under **Danger Zone**, choose **Change visibility**, then **Public**. It can't be made private again. Then re-run the failed jobs. Every run makes this check before it builds the machine bundle, so no draft release is made while the image can't be pulled without signing in.

When a maintainer later pushes a version tag, the workflow checks the code, builds all artifacts, produces `checksums.txt`, signs build provenance with GitHub artifact attestations, and creates a **draft** release, marked pre-release for versions with a `-`. Rehearsals aren't signed, so a signature always means a tagged release. Review and validate that draft before publishing. The installer uses the latest published release; drafts and pre-releases do not become its install target.

To check provenance using GitHub CLI after downloading an archive:

```sh
gh attestation verify hutch_v0.1.0_linux_amd64.tar.gz --repo mouizahmed/hutch \
  --signer-workflow mouizahmed/hutch/.github/workflows/release.yml \
  --source-ref refs/tags/v0.1.0
```

This is separate from the automatic SHA-256 checks in `install.sh` and setup. GitHub documents [artifact attestation verification](https://cli.github.com/manual/gh_attestation_verify).

## Notes and docs

Each release has notes in `docs/releases/vX.Y.Z.md`, like the earlier ones: what's new, fixes, and upgrading. Add the release to the table in [the release notes](changelog.md), which the README links to. The docs site lists `docs/releases/` on its own. When the commands or settings changed, regenerate their references:

```sh
go test ./cmd/hutch -run TestCLIReference -update
go test ./internal/config -run TestSettingsReference -update
cd site && npm run check
```

The workflow's draft only links the changelog; set its text from the notes before publishing:

```sh
gh release edit vX.Y.Z --notes-file docs/releases/vX.Y.Z.md
```

## Before publishing

Record the candidate commit, artifact hashes, tested platforms and agent versions, test results, and known limitations. Validate a clean install from downloaded artifacts, private repository and template setup, native agent/MCP authentication, box sleep/wake and recovery, work preservation, credential isolation, and live daemon upgrades. Check accurate, deduplicated notifications over an extended idle period; legitimate events should notify at any hour.

Both Firecracker and gVisor need actual runtime and isolation tests. macOS and Windows builds need real client checks. Release rehearsal, signing, and public install URLs must also be exercised in GitHub before considering the pipeline proven.

No release or deployment is performed by the local build scripts.
