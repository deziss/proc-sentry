# Changelog

Release notes for tagged versions come from the commit log (see [DEPLOYMENT.md](DEPLOYMENT.md)).
This file holds changes that are not released yet.

## [Unreleased]

### Added

- **Read-only MCP endpoint at `POST /mcp`**, enabled by `MCP_TOKEN` (at least 32 characters) and
  authenticated with `Authorization: Bearer`. Six tools answer from the last published snapshot:
  `list_top_cpu_processes`, `list_top_memory_processes`, `list_top_disk_processes`, `get_process`,
  `get_scan_summary` and `get_exporter_health`. No full command lines are read or shown.
