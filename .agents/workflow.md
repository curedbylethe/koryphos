## Release methodology

This repository uses the centralized `curedbylethe/release-infra` pipeline with strict separation of responsibilities:

- **Release Prep (PR mode):** The centralized `curedbylethe/release-infra` reusable workflows prepare a release pull request with the version-file updates (`VERSION`, `cmd/koryphos/assets.go`) and the rendered `CHANGELOG.md` section. Version selection is always explicit (`patch`, `minor`, `major`, or an exact version) and never derives from commit types or PR categories. Merging the generated `release/v*` pull request creates the tag automatically; the tag job uses the `RELEASE_TOKEN` secret, so the tag push triggers the Release workflow.
- **GoReleaser:** Sole publisher of GitHub Releases, checksums (`SHA256SUMS`), and macOS archives. Do not call `gh release create` or `gh release edit` to publish releases, and do not create tags by hand.
- **GitHub Actions:** The existing Release workflow verifies on macOS, publishes through GoReleaser, and distributes through a source formula PR in curedbylethe/homebrew-tap.

### Maintainer release procedure

- This repository uses PR mode (`.release-infra.json`: `"mode": "pr"`). Follow the [maintainer checklist](../docs/verification.md#publish-a-release): dispatch the Release Prep workflow with an explicit bump, review and merge the generated release pull request, and let the automatic tag start the Release workflow.
- Generated version and changelog changes belong to release-infra. Do not hand-edit them outside the generated pull request.
- The `RELEASE_TOKEN` repository secret (fine-grained token with Contents and Pull requests write access only to this repository) must exist before a release pull request merges; without it the automatic tag step cannot run. `HOMEBREW_TAP_TOKEN` already exists.

### Single source of truth

`CHANGELOG.md` is the single source of truth for release notes. GitHub Releases publish the exact section matching the release tag. Existing manual history in `CHANGELOG.md` is preserved byte-for-byte on every release.

### Agent restrictions

Agents must not:

- Initiate releases or dispatch Release Prep, except a non-mutating dry run when requested. An explicit maintainer instruction may authorize dispatching Release Prep and merging its generated pull request for a named release.
- Run `goreleaser release` locally.
- Bump versions in manifests (`VERSION`, `package.json`, `Cargo.toml`, `Info.plist`, or equivalent).
- Create or push release tags (`v*`).
- Manually edit generated version sections in `CHANGELOG.md` unless explicitly instructed by the maintainer.
- Publish packages to Homebrew, npm, or GitHub Releases.

For release-readiness checks, use the existing read-only `/engentic-release` skill.

---

## Pull request writing

Pull requests feed automated changelog generation. Write PR titles and descriptions for users, not as implementation chronology. Keep PR bodies compatible with Engentic upstream hygiene rules (no local paths, plan IDs, Linear keys, or tool/skill names).

### PR title

- Use a concise, user-facing imperative summary describing the observable change.
- Avoid commit-by-commit lists or internal task IDs.

### PR body sections (lightweight and optional where noted)

```markdown
## Summary
What changed for users and why.

## Release notes
One concise user-facing sentence (or bullet) for CHANGELOG.md. Omit if the PR title is already clear and user-facing.

## Breaking changes
Describe incompatible behavior changes. Omit if none.

## Migration
State exact upgrade steps users must follow. Omit if none.
```

### Labels

Category labels map to Keep a Changelog sections for display grouping only:

| Label (or alias) | Changelog section |
| :--------------- | :---------------- |
| `breaking-change` (`breaking`, `kind:breaking`) | `Breaking Changes` |
| `kind:security` (`security`) | `Security` |
| `kind:feature` (`feature`, `enhancement`, `feat`) | `Added` |
| `kind:changed` (`changed`) | `Changed` |
| `kind:performance` (`performance`, `perf`) | `Performance` |
| `kind:deprecated` (`deprecated`) | `Deprecated` |
| `kind:removed` (`removed`) | `Removed` |
| `kind:fix` (`fix`, `bug`) | `Fixed` |
| `kind:docs` (`docs`, `documentation`) | `Documentation` |

Unlabeled PRs are never dropped; they appear in `Other Changes` with a preview warning.

### Breaking changes and migration notes

Declare a breaking change using any of:

- The `breaking-change` label,
- A populated `## Breaking changes` section or `BREAKING CHANGE:` line in the PR body, or
- A `!:` indicator in the PR title (for example, `feat!: drop legacy flag`).

Include exact upgrade steps under `## Migration` whenever a breaking change exists.

### Changelog exclusion rules

Exclude internal-only PRs (CI tweaks, refactors with zero user-visible effect, formatting) with any of:

- Label: `changelog:skip` (aliases: `skip-changelog`, `no-changelog`, `skip-release-notes`)
- Body marker: `<!-- changelog:skip -->`
- Body line: `Changelog: none`

Do not combine exclusion markers with a breaking-change signal. The changelog generator fails closed on that conflict.

### Version-selection independence

PR categorization and labels never determine the release version bump. A PR labeled `enhancement` or `kind:feature` does not imply a `minor` release, and a `breaking-change` label does not trigger a `major` release automatically. The maintainer always chooses `patch`, `minor`, `major`, or an exact version explicitly.
