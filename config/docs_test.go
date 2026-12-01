package config

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestReadmeDocumentsEveryEnvVar keeps the README configuration table honest. The
// exporter's whole surface is environment variables, and three of them
// (PASSWD_PATH, METRIC_SCHEMA, PORT_RESOLVE_BUDGET, LIVENESS_FAILURE_THRESHOLD) were
// added by the reliability work without ever reaching the docs. This test makes that
// class of drift impossible: adding an os.Getenv without documenting it fails CI.
func TestReadmeDocumentsEveryEnvVar(t *testing.T) {
	root := repoRoot(t)

	src, err := os.ReadFile(filepath.Join(root, "config", "config.go"))
	if err != nil {
		t.Fatalf("read config.go: %v", err)
	}
	doc, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}

	declared := map[string]bool{}
	for _, m := range regexp.MustCompile(`os\.Getenv\("([A-Z0-9_]+)"\)`).FindAllStringSubmatch(string(src), -1) {
		declared[m[1]] = true
	}
	if len(declared) == 0 {
		t.Fatal("no os.Getenv calls found in config/config.go; the regex needs updating")
	}

	documented := map[string]bool{}
	for _, m := range regexp.MustCompile("`([A-Z][A-Z0-9_]{2,})`").FindAllStringSubmatch(string(doc), -1) {
		documented[m[1]] = true
	}

	for name := range declared {
		if !documented[name] {
			t.Errorf("env var %s is read by config.Load but not documented in README.md", name)
		}
	}
}

// TestDocumentedDefaultsMatchCode checks the other half of the same contract: the
// default values printed in the README table must be what the code actually uses.
func TestDocumentedDefaultsMatchCode(t *testing.T) {
	root := repoRoot(t)
	doc, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load with no env: %v", err)
	}

	want := map[string]string{
		"TOP_N":                      strconv.Itoa(cfg.TopN),
		"METRICS_PORT":               cfg.Port,
		"PROCFS_PATH":                cfg.ProcFSPath,
		"PASSWD_PATH":                cfg.PasswdPath,
		"LIVENESS_FAILURE_THRESHOLD": strconv.Itoa(cfg.LivenessFailures),
		"ENABLE_DISK_IO":             boolStr(cfg.EnableDiskIO),
		"ENABLE_PORTS":               boolStr(cfg.EnablePorts),
		"SCRAPE_INTERVAL":            durationStr(cfg.UpdateInterval),
		"PORT_RESOLVE_BUDGET":        durationStr(cfg.PortResolveBudget),
		"LIVENESS_STALL_TIMEOUT":     durationStr(cfg.LivenessStallTimeout),
		"METRIC_SCHEMA":              string(cfg.MetricSchema),
	}

	// Grab only the configuration table rows so prose elsewhere cannot satisfy them.
	inTable := false
	rows := map[string]string{}
	for _, line := range strings.Split(string(doc), "\n") {
		if strings.HasPrefix(line, "| Variable |") {
			inTable = true
			continue
		}
		if !inTable {
			continue
		}
		if !strings.HasPrefix(line, "|") {
			inTable = false
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) < 3 {
			continue
		}
		name := strings.Trim(strings.TrimSpace(cells[1]), "`")
		def := strings.Trim(strings.TrimSpace(cells[2]), "`")
		rows[name] = def
	}

	for name, wantDefault := range want {
		got, ok := rows[name]
		if !ok {
			t.Errorf("README configuration table has no row for %s", name)
			continue
		}
		if got != wantDefault {
			t.Errorf("%s: README documents default %q but config.Load() uses %q", name, got, wantDefault)
		}
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	// Tests run in the package directory, so the repo root is one level above config/.
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot determine test file path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(thisFile), ".."))
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func durationStr(d time.Duration) string {
	if d%time.Second == 0 {
		return strconv.Itoa(int(d/time.Second)) + "s"
	}
	if d%time.Millisecond == 0 {
		return strconv.Itoa(int(d/time.Millisecond)) + "ms"
	}
	return d.String()
}
