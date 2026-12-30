package mcp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/deziss/proc-sentry/collector"
)

const testToken = "test-token-0123456789abcdef0123456789"

// fakeSource serves a fixed snapshot and health. It never touches /proc.
type fakeSource struct {
	snap   *collector.Snapshot
	health collector.Health
}

func (f fakeSource) Published() *collector.Snapshot { return f.snap }
func (f fakeSource) Health() collector.Health       { return f.health }

func sampleSource() fakeSource {
	nginx := &collector.Process{PID: 100, User: "alice", Command: "nginx", Runtime: "host",
		CPUPct: 42.5, CPUValid: true, MemRSS: 1e9, DiskRead: 5, DiskWrite: 7,
		Ports: ":80", FullPath: "/usr/sbin/nginx", StartTimeSeconds: 1700000000}
	pg := &collector.Process{PID: 200, User: "postgres", Command: "postgres", Runtime: "docker",
		ContainerID: "abc123", CPUPct: 10, CPUValid: true, MemRSS: 2e9, DiskRead: 50, DiskWrite: 1}
	snap := &collector.Snapshot{
		Sequence:    9,
		CollectedAt: time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC),
		Scanned:     120, Collected: 118,
		ByRuntime: map[string]int{"host": 100, "docker": 18},
		Samples:   []*collector.Process{nginx, pg},
		Lists: [4][]*collector.Process{
			collector.DimIndexCPU:       {nginx, pg},
			collector.DimIndexMemory:    {pg, nginx},
			collector.DimIndexDiskRead:  {pg},
			collector.DimIndexDiskWrite: {nginx},
		},
		Counts: [4]int{2, 2, 1, 1},
	}
	return fakeSource{snap: snap, health: collector.Health{
		HasSnapshot: true, SnapshotAge: 2 * time.Second, ReadinessTimeout: 15 * time.Second, LivenessThreshold: 3,
	}}
}

func newHandler(t *testing.T, src Source) http.Handler {
	t.Helper()
	h, err := New(src, testToken, "test")
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func post(t *testing.T, h http.Handler, auth, origin string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://node.example:9105/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func rpc(t *testing.T, h http.Handler, method string, params any) map[string]any {
	t.Helper()
	msg := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method}
	if params != nil {
		msg["params"] = params
	}
	raw, _ := json.Marshal(msg)
	rec := post(t, h, "Bearer "+testToken, "", raw)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: HTTP %d: %s", method, rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func call(t *testing.T, h http.Handler, name string, args any) map[string]any {
	t.Helper()
	out := rpc(t, h, "tools/call", map[string]any{"name": name, "arguments": args})
	if e, ok := out["error"]; ok {
		return map[string]any{"rpc_error": e}
	}
	res, _ := out["result"].(map[string]any)
	return res
}

func TestNewRefusesAnEmptyToken(t *testing.T) {
	if _, err := New(sampleSource(), "", "x"); err == nil {
		t.Fatal("an empty token built an endpoint")
	}
}

func TestAuthentication(t *testing.T) {
	h := newHandler(t, sampleSource())
	ping := []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	cases := []struct {
		name string
		auth string
		want int
	}{
		{"no key", "", http.StatusUnauthorized},
		{"wrong key", "Bearer wrong", http.StatusUnauthorized},
		{"bare token without Bearer", testToken, http.StatusUnauthorized},
		{"right key", "Bearer " + testToken, http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := post(t, h, c.auth, "", ping)
			if rec.Code != c.want {
				t.Fatalf("HTTP %d, want %d", rec.Code, c.want)
			}
			if rec.Code == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatal("401 without WWW-Authenticate: Bearer")
			}
		})
	}

	// A key in the query string is not read.
	req := httptest.NewRequest(http.MethodPost, "http://node.example/mcp?token="+testToken, bytes.NewReader(ping))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("key in query string: HTTP %d, want 401", rec.Code)
	}
}

func TestMethodOriginAndSize(t *testing.T) {
	h := newHandler(t, sampleSource())

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://node.example/mcp", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: HTTP %d, want 405", rec.Code)
	}

	ping := []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if rec := post(t, h, "Bearer "+testToken, "https://evil.example", ping); rec.Code != http.StatusForbidden {
		t.Fatalf("foreign Origin: HTTP %d, want 403", rec.Code)
	}
	if rec := post(t, h, "Bearer "+testToken, "http://node.example:9105", ping); rec.Code != http.StatusOK {
		t.Fatalf("same-origin: HTTP %d, want 200", rec.Code)
	}

	big := bytes.Repeat([]byte("a"), 2<<20)
	if rec := post(t, h, "Bearer "+testToken, "", big); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("2 MiB body: HTTP %d, want 413", rec.Code)
	}
}

func TestProtocolMessages(t *testing.T) {
	h := newHandler(t, sampleSource())

	out := rpc(t, h, "initialize", map[string]any{"protocolVersion": "2025-06-18"})
	res := out["result"].(map[string]any)
	if res["protocolVersion"] != "2025-06-18" {
		t.Fatalf("a supported version is not echoed: %v", res["protocolVersion"])
	}
	if info := res["serverInfo"].(map[string]any); info["name"] != "proc-sentry" {
		t.Fatalf("serverInfo = %v", info)
	}

	out = rpc(t, h, "initialize", map[string]any{"protocolVersion": "1999-01-01"})
	if got := out["result"].(map[string]any)["protocolVersion"]; got != ProtocolLatest {
		t.Fatalf("unknown version answered with %v, want %s", got, ProtocolLatest)
	}

	if out := rpc(t, h, "ping", nil); out["result"] == nil {
		t.Fatalf("ping: %v", out)
	}

	rec := post(t, h, "Bearer "+testToken, "", []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
		t.Fatalf("notification: HTTP %d body %q, want 202 and no body", rec.Code, rec.Body.String())
	}

	cases := []struct {
		name string
		body string
		code int
		err  string
	}{
		{"batch refused", `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, http.StatusBadRequest, "-32600"},
		{"parse error", `{"jsonrpc":`, http.StatusBadRequest, "-32700"},
		{"wrong jsonrpc", `{"jsonrpc":"1.0","id":1,"method":"ping"}`, http.StatusBadRequest, "-32600"},
		{"unknown method", `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, http.StatusOK, "-32601"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := post(t, h, "Bearer "+testToken, "", []byte(c.body))
			if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.err) {
				t.Fatalf("HTTP %d body %s; want %d and %s", rec.Code, rec.Body.String(), c.code, c.err)
			}
		})
	}
}

func TestToolsAreReadOnlyWithStrictSchemas(t *testing.T) {
	h := newHandler(t, sampleSource())
	out := rpc(t, h, "tools/list", nil)
	list := out["result"].(map[string]any)["tools"].([]any)
	want := map[string]bool{
		"list_top_cpu_processes": false, "list_top_memory_processes": false, "list_top_disk_processes": false,
		"get_process": false, "get_scan_summary": false, "get_exporter_health": false,
	}
	for _, x := range list {
		tl := x.(map[string]any)
		name := tl["name"].(string)
		if _, ok := want[name]; !ok {
			t.Fatalf("unexpected tool %s", name)
		}
		want[name] = true
		ann := tl["annotations"].(map[string]any)
		if ann["readOnlyHint"] != true || ann["destructiveHint"] != false {
			t.Errorf("%s: annotations %v", name, ann)
		}
		schema := tl["inputSchema"].(map[string]any)
		if schema["additionalProperties"] != false {
			t.Errorf("%s: schema is not strict", name)
		}
		if desc, _ := tl["description"].(string); len(desc) == 0 {
			t.Errorf("%s: no description", name)
		}
	}
	for name, seen := range want {
		if !seen {
			t.Errorf("tool %s is not listed", name)
		}
	}
	if len(list) < 5 || len(list) > 12 {
		t.Errorf("%d tools; the contract asks for 5-12", len(list))
	}
}

func TestEachToolAnswers(t *testing.T) {
	h := newHandler(t, sampleSource())

	res := call(t, h, "list_top_cpu_processes", map[string]any{})
	obj := res["structuredContent"].(map[string]any)
	procs := obj["processes"].([]any)
	if len(procs) != 2 || procs[0].(map[string]any)["pid"] != float64(100) || procs[0].(map[string]any)["rank"] != float64(1) {
		t.Fatalf("cpu list = %v", obj)
	}

	obj = call(t, h, "list_top_cpu_processes", map[string]any{"limit": 1})["structuredContent"].(map[string]any)
	if obj["returned"] != float64(1) || obj["truncated"] != true {
		t.Fatalf("limit 1 should truncate: %v", obj)
	}

	obj = call(t, h, "list_top_memory_processes", map[string]any{})["structuredContent"].(map[string]any)
	if top := obj["processes"].([]any)[0].(map[string]any); top["pid"] != float64(200) {
		t.Fatalf("memory top = %v", top)
	}

	obj = call(t, h, "list_top_disk_processes", map[string]any{"direction": "write"})["structuredContent"].(map[string]any)
	if top := obj["processes"].([]any)[0].(map[string]any); top["pid"] != float64(100) || obj["by"] != "disk_write" {
		t.Fatalf("disk write top = %v", obj)
	}
	obj = call(t, h, "list_top_disk_processes", map[string]any{})["structuredContent"].(map[string]any)
	if obj["by"] != "disk_read" {
		t.Fatalf("disk default should be read: %v", obj["by"])
	}

	obj = call(t, h, "get_process", map[string]any{"pid": 200})["structuredContent"].(map[string]any)
	proc := obj["process"].(map[string]any)
	if proc["container_id"] != "abc123" || proc["runtime"] != "docker" {
		t.Fatalf("get_process = %v", proc)
	}
	if miss := call(t, h, "get_process", map[string]any{"pid": 999}); miss["isError"] != true {
		t.Fatalf("missing pid: %v", miss)
	}

	obj = call(t, h, "get_scan_summary", map[string]any{})["structuredContent"].(map[string]any)
	if obj["scanned"] != float64(120) || obj["sequence"] != float64(9) {
		t.Fatalf("scan summary = %v", obj)
	}

	obj = call(t, h, "get_exporter_health", map[string]any{})["structuredContent"].(map[string]any)
	if obj["status"] != "ready" || obj["live"] != true {
		t.Fatalf("health = %v", obj)
	}
}

// Command lines may hold secrets. The exporter exports only the short name, so the endpoint
// must not show a full command line, and must not show anything it does not already export.
func TestNoFullCommandLineIsShown(t *testing.T) {
	h := newHandler(t, sampleSource())
	for _, name := range []string{"list_top_cpu_processes", "get_process"} {
		args := map[string]any{}
		if name == "get_process" {
			args["pid"] = 100
		}
		raw, _ := json.Marshal(call(t, h, name, args))
		if strings.Contains(string(raw), "cmdline") || strings.Contains(string(raw), "argv") {
			t.Fatalf("%s mentions a command line: %s", name, raw)
		}
		if !strings.Contains(string(raw), "command_name") {
			t.Fatalf("%s does not carry the short command name", name)
		}
	}
}

func TestBadArgumentsAreMendable(t *testing.T) {
	h := newHandler(t, sampleSource())
	cases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{"unknown field", "list_top_cpu_processes", map[string]any{"sort": "name"}},
		{"limit above the cap", "list_top_cpu_processes", map[string]any{"limit": 501}},
		{"limit negative", "list_top_cpu_processes", map[string]any{"limit": -3}},
		{"pid as a string", "get_process", map[string]any{"pid": "100"}},
		{"pid zero", "get_process", map[string]any{"pid": 0}},
		{"bad direction", "list_top_disk_processes", map[string]any{"direction": "both"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := call(t, h, c.tool, c.args)
			if res["isError"] != true {
				t.Fatalf("want isError, got %v", res)
			}
		})
	}
	out := rpc(t, h, "tools/call", map[string]any{"name": "delete_everything", "arguments": map[string]any{}})
	if e, ok := out["error"].(map[string]any); !ok || e["code"] != float64(-32602) {
		t.Fatalf("unknown tool: %v", out)
	}
}

func TestBeforeTheFirstPass(t *testing.T) {
	h := newHandler(t, fakeSource{})
	for _, name := range []string{"list_top_cpu_processes", "get_scan_summary", "get_process"} {
		args := map[string]any{}
		if name == "get_process" {
			args["pid"] = 1
		}
		if res := call(t, h, name, args); res["isError"] != true {
			t.Fatalf("%s before any pass: %v", name, res)
		}
	}
	obj := call(t, h, "get_exporter_health", map[string]any{})["structuredContent"].(map[string]any)
	if obj["status"] != "not_live" && obj["status"] != "not_ready" {
		t.Fatalf("health before any pass = %v", obj["status"])
	}
}
