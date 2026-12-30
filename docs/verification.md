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

## Publish a release

Release preparation runs in PR mode through the centralized
`curedbylethe/release-infra` pipeline. The maintainer runs these steps after
merging the reviewed candidate and checking
[macOS CI](../.github/workflows/check.yml) on clean, current `main`.

Two repository Actions secrets must exist. Set `HOMEBREW_TAP_TOKEN` to a
fine-grained token with Contents and Pull requests write access only to
`curedbylethe/homebrew-tap`. Set `RELEASE_TOKEN` to a fine-grained token with
Contents and Pull requests write access only to this repository; the merged
release pull request uses it to create the tag that starts the Release
workflow. Check secret names with `gh secret list`; never print secret values.

1. Dispatch the [Release Prep workflow](../.github/workflows/release-prep.yml)
   from the Actions tab on `main`, with an explicit `bump_or_version` value:
   `patch`, `minor`, `major`, or an exact version such as `0.1.1`. Set
   `dry_run` to preview the changes without opening a pull request.
2. Review the generated release pull request. It updates both version files
   (`VERSION` and the `version` variable in `cmd/koryphos/assets.go`) and the
   `CHANGELOG.md` section. Do not hand-edit the generated changes.
3. Merge the release pull request. The tag is created automatically, and the
   [release workflow](../.github/workflows/release.yml) starts from the tag:
   macOS verification, GoReleaser publication, then the Homebrew source
   formula update. Do not create tags or GitHub Releases by hand.

Check the release workflow, both macOS archives and the checksum attestation.
Download the assets for the new tag to a new directory and verify them.

```sh
assets=$(mktemp -d)
gh release download "v$(cat VERSION)" --dir "$assets"
(cd "$assets" && shasum -a 256 -c SHA256SUMS)
```

A formula update pull request appears in `curedbylethe/homebrew-tap`; review
and merge it there. Verify both [installation methods](../README.md#install)
outside the checkout, using a fresh Go module cache and checking each
installed binary separately.

If publishing fails, keep the tag. Follow the
[recovery guide](https://github.com/curedbylethe/release-infra/blob/3706a3f4c7e9c432612aa397995cc427269566e7/docs/security-and-operations.md#partial-failure-recovery-runbooks)
before retrying the workflow with the existing tag. For a defective binary,
use a known good revision and prepare a reviewed patch. Preserve run directories
and their matching CLI for recovery.
