// Package mcp serves proc-sentry's read-only Model Context Protocol endpoint.
//
// The endpoint speaks the Streamable HTTP transport in its stateless form: one JSON-RPC
// message per POST, JSON answers, and 405 for GET and DELETE. It is implemented here, on
// the standard library, rather than with the official Go SDK: the SDK needs a newer Go
// and more dependencies than this exporter allows, and the surface is six read-only tools.
//
// Every tool reads the snapshot the collection loop already published, plus the exporter's
// health. Nothing here reads /proc, which keeps the scrape-path rule intact and means a
// request cannot make the exporter do collection work. Command lines are never read: the
// command shown is the short process name the exporter already exports as its command
// label, and the exe path and ports are shown only as the v1 labels already expose them.
package mcp

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/deziss/proc-sentry/collector"
)

const (
	// ProtocolLatest is the version the server answers when the client asks for one it does
	// not know.
	ProtocolLatest = "2025-11-25"

	maxBodyBytes = 1 << 20
	defaultLimit = 10
	maxLimit     = 500
)

// supportedVersions are the protocol versions this server answers. Batching is not among
// them (it was removed in 2025-06-18), so a batch array is refused.
var supportedVersions = []string{ProtocolLatest, "2025-06-18"}

// Source is what the endpoint reads. The snapshot is immutable, and Health reads in-memory
// state only, so both are safe to call from a request.
type Source interface {
	Published() *collector.Snapshot
	Health() collector.Health
}

type server struct {
	src     Source
	token   []byte
	version string
}

// New returns the /mcp handler. The caller must have checked the token's length; an empty
// token would make the endpoint open, so New refuses to build one.
func New(src Source, token, version string) (http.Handler, error) {
	if token == "" {
		return nil, fmt.Errorf("mcp: an empty token would leave the endpoint open")
	}
	return &server{src: src, token: []byte(token), version: version}, nil
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	w.Header().Set("Cache-Control", "no-store")

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only; this endpoint has no event stream"})
		return
	}
	// A browser sends Origin on every cross-site POST. Refusing a mismatched one stops a page
	// on another site from reaching this endpoint through the visitor's browser.
	if origin := r.Header.Get("Origin"); origin != "" && !sameOrigin(origin, r.Host) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin requests are refused"})
		return
	}
	const prefix = "Bearer "
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, prefix) ||
		subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(auth, prefix)), s.token) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "the API key was missing or not accepted"})
		return
	}
	if v := r.Header.Get("MCP-Protocol-Version"); v != "" && !slices.Contains(supportedVersions, v) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported MCP-Protocol-Version"})
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "the request body is larger than 1 MiB"})
		return
	}
	if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 && trimmed[0] == '[' {
		writeRPC(w, http.StatusBadRequest, nil, &rpcError{Code: -32600, Message: "batch requests are not supported"}, nil)
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeRPC(w, http.StatusBadRequest, nil, &rpcError{Code: -32700, Message: "parse error"}, nil)
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		writeRPC(w, http.StatusBadRequest, req.ID, &rpcError{Code: -32600, Message: "invalid request"}, nil)
		return
	}
	// A message without an id is a notification: it gets 202 and no body.
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	result, rpcErr := s.dispatch(req)
	writeRPC(w, http.StatusOK, req.ID, rpcErr, result)
}

func (s *server) dispatch(req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		version := ProtocolLatest
		if slices.Contains(supportedVersions, p.ProtocolVersion) {
			version = p.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "proc-sentry", "version": s.version},
			"instructions": "Read-only views of the busiest processes on this node, from the last collection pass. " +
				"Command names are short process names; full command lines are never shown.",
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		defs := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			defs = append(defs, t.def)
		}
		return map[string]any{"tools": defs}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid params"}
		}
		t, ok := toolByName(p.Name)
		if !ok {
			return nil, &rpcError{Code: -32602, Message: "unknown tool"}
		}
		return t.run(s.src, p.Arguments), nil
	default:
		return nil, &rpcError{Code: -32601, Message: "method not found"}
	}
}

// writeRPC answers one JSON-RPC message: an error if e is set, otherwise the result.
func writeRPC(w http.ResponseWriter, status int, id json.RawMessage, e *rpcError, result any) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	msg := map[string]any{"jsonrpc": "2.0", "id": id}
	if e != nil {
		msg["error"] = e
	} else {
		msg["result"] = result
	}
	writeJSON(w, status, msg)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// sameOrigin reports whether origin names the same host and port as the request's Host.
func sameOrigin(origin, host string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, host)
}

// toolResult is what a tools/call answer carries: a structured object, the same as JSON
// text, or a message the caller can act on with isError set.
func toolResult(obj map[string]any) map[string]any {
	b, err := json.Marshal(obj)
	if err != nil {
		return toolError("the result could not be encoded; see the exporter log")
	}
	return map[string]any{
		"content":           []map[string]any{{"type": "text", "text": string(b)}},
		"structuredContent": obj,
	}
}

func toolError(msg string) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": msg}},
		"isError": true,
	}
}

// decodeArgs reads a tool's arguments strictly: unknown fields are refused, and an empty
// argument object is valid.
func decodeArgs(raw json.RawMessage, v any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func limitArg(raw int) (int, error) {
	if raw == 0 {
		return defaultLimit, nil
	}
	if raw < 1 || raw > maxLimit {
		return 0, fmt.Errorf("limit must be between 1 and %d", maxLimit)
	}
	return raw, nil
}

// --- tools ---

type tool struct {
	def map[string]any
	run func(src Source, raw json.RawMessage) map[string]any
}

func toolByName(name string) (tool, bool) {
	for _, t := range tools {
		if t.def["name"] == name {
			return t, true
		}
	}
	return tool{}, false
}

func annotations() map[string]any {
	return map[string]any{
		"readOnlyHint":    true,
		"destructiveHint": false,
		"idempotentHint":  true,
		"openWorldHint":   false,
	}
}

func schema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func limitProp() map[string]any {
	return map[string]any{"type": "integer", "minimum": 1, "maximum": maxLimit, "default": defaultLimit,
		"description": "Maximum rows to return."}
}

func def(name, description string, input map[string]any) map[string]any {
	return map[string]any{"name": name, "description": description, "inputSchema": input, "annotations": annotations()}
}

// rankedList answers one ranked dimension of the last pass. The collector already sorted
// and capped each list (see rankDimensions), so this only slices it.
func rankedList(src Source, limit int, pick func(*collector.Snapshot) []*collector.Process, by string) map[string]any {
	snap := src.Published()
	if snap == nil {
		return toolError("the exporter has not finished its first collection pass; retry in a few seconds.")
	}
	list := pick(snap)
	truncated := len(list) > limit
	if truncated {
		list = list[:limit]
	}
	procs := make([]map[string]any, 0, len(list))
	for i, p := range list {
		procs = append(procs, processObject(i+1, p))
	}
	return toolResult(map[string]any{
		"by": by, "limit": limit, "returned": len(procs), "truncated": truncated,
		"sequence": snap.Sequence, "collected_at": snap.CollectedAt.UTC().Format(time.RFC3339),
		"processes": procs,
	})
}

// argError is the caller-facing text for a bad argument object.
func argError(err error) map[string]any {
	return toolError("invalid arguments: " + err.Error() + ". Check the tool's input schema.")
}

// listTool builds a list tool that takes only a limit.
func listTool(name, description, by string, pick func(*collector.Snapshot) []*collector.Process) tool {
	return tool{
		def: def(name, description, schema(map[string]any{"limit": limitProp()})),
		run: func(src Source, raw json.RawMessage) map[string]any {
			var a struct {
				Limit int `json:"limit"`
			}
			if err := decodeArgs(raw, &a); err != nil {
				return argError(err)
			}
			limit, err := limitArg(a.Limit)
			if err != nil {
				return toolError(err.Error() + ".")
			}
			return rankedList(src, limit, pick, by)
		},
	}
}

// processObject is the per-process view. It carries what the exporter already exports, and
// it has no full command line: command_name is the kernel's short name (comm).
func processObject(rank int, p *collector.Process) map[string]any {
	o := map[string]any{
		"pid":                p.PID,
		"user":               p.User,
		"command_name":       p.Command,
		"runtime":            p.Runtime,
		"cpu_percent":        p.CPUPct,
		"cpu_valid":          p.CPUValid,
		"memory_rss_bytes":   p.MemRSS,
		"disk_read_bytes":    p.DiskRead,
		"disk_write_bytes":   p.DiskWrite,
		"ports":              p.Ports,
		"full_path":          p.FullPath,
		"start_time_seconds": p.StartTimeSeconds,
	}
	if rank > 0 {
		o["rank"] = rank
	}
	if p.ContainerID != "" {
		o["container_id"] = p.ContainerID
	}
	return o
}

var tools = []tool{
	listTool("list_top_cpu_processes",
		"List the processes using the most CPU in the last pass. Use it to find what is loading the node.",
		"cpu", func(s *collector.Snapshot) []*collector.Process { return s.Lists[collector.DimIndexCPU] }),
	listTool("list_top_memory_processes",
		"List the processes holding the most resident memory in the last pass. Use it to find memory pressure.",
		"memory", func(s *collector.Snapshot) []*collector.Process { return s.Lists[collector.DimIndexMemory] }),
	{
		def: def("list_top_disk_processes",
			"List the processes doing the most disk reads or writes, cumulative since process start. Use it to find I/O-heavy work.",
			schema(map[string]any{
				"direction": map[string]any{"type": "string", "enum": []string{"read", "write"}, "default": "read"},
				"limit":     limitProp(),
			})),
		run: func(src Source, raw json.RawMessage) map[string]any {
			var a struct {
				Direction string `json:"direction"`
				Limit     int    `json:"limit"`
			}
			if err := decodeArgs(raw, &a); err != nil {
				return argError(err)
			}
			limit, err := limitArg(a.Limit)
			if err != nil {
				return toolError(err.Error() + ".")
			}
			switch a.Direction {
			case "", "read":
				return rankedList(src, limit, func(s *collector.Snapshot) []*collector.Process {
					return s.Lists[collector.DimIndexDiskRead]
				}, "disk_read")
			case "write":
				return rankedList(src, limit, func(s *collector.Snapshot) []*collector.Process {
					return s.Lists[collector.DimIndexDiskWrite]
				}, "disk_write")
			default:
				return toolError("direction must be read or write.")
			}
		},
	},
	{
		def: def("get_process",
			"Get one process from the last pass by PID. Use it after a list tool to look at one entry; it says so if the process has gone.",
			schema(map[string]any{"pid": map[string]any{"type": "integer", "minimum": 1, "description": "The process id."}}, "pid")),
		run: func(src Source, raw json.RawMessage) map[string]any {
			var a struct {
				PID int `json:"pid"`
			}
			if err := decodeArgs(raw, &a); err != nil {
				return argError(err)
			}
			if a.PID < 1 {
				return toolError("pid must be a positive process id.")
			}
			snap := src.Published()
			if snap == nil {
				return toolError("the exporter has not finished its first collection pass; retry in a few seconds.")
			}
			for _, p := range snap.Samples {
				if p.PID == a.PID {
					return toolResult(map[string]any{
						"sequence": snap.Sequence, "collected_at": snap.CollectedAt.UTC().Format(time.RFC3339),
						"process": processObject(0, p),
					})
				}
			}
			return toolError("no process with that pid in the last pass; it may have exited or is not in the scan.")
		},
	},
	{
		def: def("get_scan_summary",
			"Summarise the last pass: how many processes were scanned and collected, and how many runtimes they came from. Use it to judge how complete the process lists are.",
			schema(map[string]any{})),
		run: func(src Source, _ json.RawMessage) map[string]any {
			snap := src.Published()
			if snap == nil {
				return toolError("the exporter has not finished its first collection pass; retry in a few seconds.")
			}
			return toolResult(map[string]any{
				"sequence": snap.Sequence, "collected_at": snap.CollectedAt.UTC().Format(time.RFC3339),
				"scanned": snap.Scanned, "collected": snap.Collected,
				"by_runtime": snap.ByRuntime,
				"selected": map[string]int{
					"cpu": snap.Counts[collector.DimIndexCPU], "memory": snap.Counts[collector.DimIndexMemory],
					"disk_read": snap.Counts[collector.DimIndexDiskRead], "disk_write": snap.Counts[collector.DimIndexDiskWrite],
				},
			})
		},
	},
	{
		def: def("get_exporter_health",
			"Report whether the exporter is live and ready, how old its last pass is, and whether its loop is failing or stalled. Use it when the numbers look stale.",
			schema(map[string]any{})),
		run: func(src Source, _ json.RawMessage) map[string]any {
			h := src.Health()
			status := "not_live"
			switch {
			case h.Ready():
				status = "ready"
			case h.Live():
				status = "not_ready"
			}
			return toolResult(map[string]any{
				"status": status, "live": h.Live(), "ready": h.Ready(),
				"has_snapshot":              h.HasSnapshot,
				"snapshot_age_seconds":      h.SnapshotAge.Seconds(),
				"sequence":                  h.Sequence,
				"consecutive_failures":      h.ConsecutiveFailures,
				"liveness_threshold":        h.LivenessThreshold,
				"loop_stalled":              h.LoopStalled,
				"loop_stall_age_seconds":    h.LoopStallAge.Seconds(),
				"readiness_timeout_seconds": h.ReadinessTimeout.Seconds(),
			})
		},
	},
}
