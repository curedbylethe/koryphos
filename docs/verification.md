# Check a local build

From a checkout with Git and Go on macOS, run the checks below for the revision
you are evaluating. The final commands install the CLI and extract its companion
skill into a temporary directory.

```sh
test -z "$(gofmt -l .)"
go mod verify
go vet ./...
go test ./...
go test -race ./...
go build ./...
dest=$(mktemp -d)
GOBIN="$dest" go install ./cmd/koryphos
"$dest/koryphos" version
"$dest/koryphos" skill install "$dest/koryphos-skill"
```

Unit tests use fake cmux and harness executables. Temporary Git repositories exercise concurrent reservations, interrupted writes, stale checkouts and reviewed dependencies. No test needs an inference subscription. Run the live procedure only with authorized local sessions.

## Publish the first release

The maintainer runs these steps after merging the reviewed candidate and
checking [macOS CI](../.github/workflows/check.yml) on clean, current `main`.
Use Git push access and an authenticated GitHub CLI. Set the repository
Actions secret `HOMEBREW_TAP_TOKEN` to a fine-grained token with Contents and
Pull requests write access only to `curedbylethe/homebrew-tap`. Merge the initial
`Formula/koryphos.rb` in the tap first. The reusable workflow updates an existing
formula and skips the update without credentials.

Install the [release-infra prerequisites](https://github.com/curedbylethe/release-infra/tree/3706a3f4c7e9c432612aa397995cc427269566e7#prerequisites).
From the Koryphos root, use the same tooling revision as the release workflow.

```sh
infra=$(mktemp -d)
git clone https://github.com/curedbylethe/release-infra.git "$infra"
git -C "$infra" checkout --detach 3706a3f4c7e9c432612aa397995cc427269566e7
npm ci --prefix "$infra"
GITHUB_TOKEN=$(gh auth token) "$infra/bin/release-preview" 0.1.0 --repo .
GITHUB_TOKEN=$(gh auth token) "$infra/bin/release" 0.1.0 --repo . --dry-run
```

Check the generated notes and warnings. With no previous tag, the dry run must
show `current=0.0.0 next=0.1.0 tag=v0.1.0 mode=direct`. The release includes the
manual notes under Unreleased. The next command commits the release and
atomically pushes main and the annotated tag. Run it only once.

```sh
GITHUB_TOKEN=$(gh auth token) "$infra/bin/release" 0.1.0 --repo .
```

Check the [release workflow](../.github/workflows/release.yml), both macOS
archives and the checksum attestation. Download the assets to a new directory.

```sh
assets=$(mktemp -d)
gh release download v0.1.0 --dir "$assets"
(cd "$assets" && shasum -a 256 -c SHA256SUMS)
```

Review and merge the generated formula PR in the tap. Verify both
[installation methods](../README.md#install) outside the checkout, using a
fresh Go module cache and checking each installed binary separately.

If publishing fails, keep the tag. Follow the
[recovery guide](https://github.com/curedbylethe/release-infra/blob/3706a3f4c7e9c432612aa397995cc427269566e7/docs/security-and-operations.md#partial-failure-recovery-runbooks)
before retrying the workflow with the existing tag. For a defective binary,
use a known good revision and prepare a reviewed patch. Preserve run directories
and their matching CLI for recovery.
