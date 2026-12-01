package collector

import (
	"math"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSanitizeLabel(t *testing.T) {
	tests := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"empty", "", 255, ""},
		{"plain_ascii_untouched", "nginx", 255, "nginx"},
		{"valid_utf8_untouched", "café-ünïcode", 255, "café-ünïcode"},
		{
			name: "invalid_utf8_replaced",
			in:   "bad\xff\xfe",
			max:  255,
			want: "bad" + string(utf8.RuneError) + string(utf8.RuneError),
		},
		{
			name: "lone_continuation_byte",
			in:   "\x80abc",
			max:  255,
			want: string(utf8.RuneError) + "abc",
		},
		{"control_chars_become_spaces", "a\tb\nc\x00d", 255, "a b c d"},
		{"newline_only", "\n", 255, " "},
		{
			// The 3-byte marker counts against the limit: 7 x's + "…" = 10 bytes.
			name: "truncated_with_marker",
			in:   strings.Repeat("x", 20),
			max:  10,
			want: strings.Repeat("x", 7) + truncationMarker,
		},
		{
			name: "already_within_limit",
			in:   strings.Repeat("x", 10),
			max:  10,
			want: strings.Repeat("x", 10),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitizeLabel(tt.in, tt.max)
			if got != tt.want {
				t.Errorf("want %q, got %q", tt.want, got)
			}
			// The whole point: the result must be usable as a label value, i.e. valid
			// UTF-8. prometheus.NewConstMetric rejects invalid UTF-8.
			if !utf8.ValidString(got) {
				t.Errorf("result is not valid UTF-8: %q", got)
			}
			// The cap is strict: series size must be bounded by the documented limit.
			if len(got) > tt.max {
				t.Errorf("length %d exceeds cap %d", len(got), tt.max)
			}
			for i := 0; i < len(got); i++ {
				if c := got[i]; c < 0x20 || c == 0x7f {
					t.Errorf("result still contains control character %#x at %d: %q", c, i, got)
					break
				}
			}
		})
	}
}

// TestSanitizeLabelTruncatesOnRuneBoundary guards against producing half a multi-byte
// character when cutting a long path.
func TestSanitizeLabelTruncatesOnRuneBoundary(t *testing.T) {
	in := strings.Repeat("é", 50) // 2 bytes each
	got := sanitizeLabel(in, 11)
	if !utf8.ValidString(got) {
		t.Fatalf("truncated value is invalid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, truncationMarker) {
		t.Errorf("expected a truncation marker, got %q", got)
	}
}

// TestSanitizeLabelFastPathDoesNotAllocate keeps the common case (a clean, short command
// name) free of allocations, since it runs for every emitted process.
func TestSanitizeLabelFastPathDoesNotAllocate(t *testing.T) {
	clean := "node_exporter-v2.3"
	allocs := testing.AllocsPerRun(100, func() {
		_ = sanitizeLabel(clean, maxCommandLen)
	})
	if allocs != 0 {
		t.Errorf("clean input should not allocate, got %v allocs/op", allocs)
	}
}

func TestFinite(t *testing.T) {
	if finite(math.NaN()) || finite(math.Inf(1)) || finite(math.Inf(-1)) {
		t.Error("NaN and ±Inf must not be exportable")
	}
	if !finite(0) || !finite(-1.5) || !finite(1e308) {
		t.Error("ordinary values must be exportable")
	}
}
