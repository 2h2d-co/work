# Changelog

## Unreleased

### Security

- Build release binaries with Go 1.27.4, which fixes CVE-2026-97033 to CVE-2026-97043 and
  CVE-2026-97054 in the Go toolchain and standard library. govulncheck reports none of them as
  reachable from `work`.

## [0.0.2] - 2026-10-21

### Changed

- Built release binaries with Go 1.27.3, which requires macOS 13 Ventura or later.

## [0.0.1] - 2026-08-27

### Added

- Add the initial `work` CLI scaffold with configuration, diagnostics, isolated repository cloning, and persisted session state.
- Add a local signed release command that authorizes an exact GitHub-built Go release manifest.

### Security

- Update the Go toolchain to 1.26.7 to include standard-library security fixes.
- Split third-party validation, GitHub-owned CGO artifact construction, local authorization, and credentialed GitHub publication into separate trust domains.
- Bind each release to a signed source commit, immutable preparation run and artifact IDs, an exact file manifest, pinned tools, and checksums.
