# Contributing

Use conventional commit subjects and a conventional PR title. The release
workflow derives versions from the merged commit subject using the generated
`cliff.toml` configuration.

Use `docs: ...` for documentation, such as README or contributor
documentation; docs-only changes produce no release. Do not change the
generated release configuration; it is maintained by devctl.
