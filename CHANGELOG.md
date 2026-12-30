# Changelog

Notable changes per released version, newest first.

## [Unreleased]

## [1.1.0] - 2026-12-30

### Added

- **Read-only MCP endpoint at `POST /mcp`**, enabled by `MCP_TOKEN` (at least 32 characters) and
  authenticated with `Authorization: Bearer`. Six tools answer from the last published snapshot:
  `list_top_cpu_processes`, `list_top_memory_processes`, `list_top_disk_processes`, `get_process`,
  `get_scan_summary` and `get_exporter_health`. No full command lines are read or shown.
