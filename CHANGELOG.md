# Changelog

## Unreleased

## [0.0.3] - 2026-12-10

### Security

- Build release binaries with Go 1.27.5. Go 1.27.4 fixes CVE-2026-97033 to CVE-2026-97043 and
  CVE-2026-97054 in the Go toolchain and standard library, none of them reachable from `work`.
  Go 1.27.5 fixes CVE-2026-97044, CVE-2026-97047, CVE-2026-97048, CVE-2026-97049,
  CVE-2026-97050, and CVE-2026-97053 in `net/http`, `net/http/httputil`, `mime/multipart`, and
  `encoding/json`. govulncheck reports GO-2026-7038 (CVE-2026-97050) in `encoding/json` as
  reachable through the JSON output of `work doctor`.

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
