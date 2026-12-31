# Contributing to Escape CLI

## Development workflow

The Escape CLI source of truth lives in the **Escape Technologies product monorepo** (private, GitLab). This GitHub repository is a **read-only mirror** — it exists for public auditability, install scripts, and GitHub Releases via goreleaser.

**Pull requests opened on this GitHub repository will not be reviewed or merged.**

If you found a bug or want to suggest a feature, please [open an issue](https://github.com/Escape-Technologies/cli/issues) and the team will handle it internally.

---

## For Escape team members

All CLI development happens inside the monorepo under `packages/cli/`. Changes are automatically mirrored to this GitHub repository on every merge to `prod`.

### Common commands (run from the monorepo root)

```bash
# Regenerate Go models after a public-api spec change
just cli-sync

# Run unit tests
just cli-test

# Lint
just cli-lint

# Build binary locally
just cli-build
```

### Releasing a new version

```bash
# 1. Bump version and commit
just cli-release patch   # bug fixes, small improvements → x.y.Z
just cli-release minor   # new commands or features → x.Y.0

# 2. Open MR, get review, merge to prod
```

That's it. CI automatically mirrors the code to GitHub and pushes the version tag — goreleaser fires and publishes the GitHub Release, Docker image, and binaries.

> For a major version bump (`X.0.0`, breaking changes), update `packages/cli/version.txt` manually and commit.

### macOS signing

The release runs on Ubuntu and signs the Intel and Apple Silicon binaries with GoReleaser's `notarize.macos` (quill) — no macOS runner, keychain, or `codesign` needed. GoReleaser waits for Apple to accept both submissions before creating archives, checksums and the Homebrew cask. Snapshot builds skip signing entirely.

Keep the following secrets in the GitHub mirror’s `release` environment, restricted to `v*` tags and `main` for manual releases.

| Secret                    | Value                                                                                         |
| ------------------------- | --------------------------------------------------------------------------------------------- |
| `MACOS_SIGN_P12`          | Base64-encoded PKCS#12 export of the Developer ID Application certificate and its private key |
| `MACOS_SIGN_PASSWORD`     | Password for the PKCS#12 export                                                               |
| `MACOS_NOTARY_KEY_BASE64` | Base64-encoded App Store Connect team API private key (`.p8`)                                 |
| `MACOS_NOTARY_KEY_ID`     | API key ID                                                                                    |
| `MACOS_NOTARY_ISSUER_ID`  | Team issuer UUID                                                                              |

If Apple rejects a submission, use its ID from the release log with `xcrun notarytool log` to investigate before retrying the tag.
