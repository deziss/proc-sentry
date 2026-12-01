package collector

import (
	"strings"
	"unicode/utf8"
)

// Length caps for label values derived from /proc. They bound series size and keep a
// hostile or pathological process (a 4 KB argv[0], a huge exe path) from producing an
// enormous label.
const (
	maxCommandLen    = 255
	maxPathLen       = 4096
	maxPortsLen      = 256
	maxContainerID   = 128
	maxUserLen       = 255
	truncationMarker = "…"
)

// sanitizeLabel normalises a string read from /proc so it is safe to use as a
// Prometheus label value.
//
// /proc contents are arbitrary bytes chosen by whoever owns the process: comm, exe and
// cmdline can contain invalid UTF-8 and control characters. client_golang panics on
// invalid UTF-8 label values, and nothing in the vendored registry or promhttp handler
// recovers that panic, so sanitising here is what keeps a local user from crashing the
// exporter on every scrape.
//
// The fast path (already valid ASCII/UTF-8, short, no control characters) does not
// allocate.
func sanitizeLabel(s string, max int) string {
	if s == "" {
		return ""
	}

	// Fast path: a clean, short value (every ordinary command name) is returned as-is
	// without allocating.
	if len(s) <= max && isCleanASCIIOrUTF8(s) {
		return s
	}

	// Normalise invalid bytes and control characters first. Replacement can *grow* the
	// string (each invalid byte becomes a 3-byte U+FFFD), so the byte cap is enforced
	// afterwards rather than before.
	if !isCleanASCIIOrUTF8(s) {
		var b strings.Builder
		b.Grow(len(s))
		for _, r := range s {
			switch {
			case r < 0x20 || r == 0x7f:
				b.WriteRune(' ')
			default:
				b.WriteRune(r) // range over a string already yields RuneError for bad bytes
			}
		}
		s = b.String()
	}

	return truncateBytes(s, max)
}

// truncateBytes caps s at max bytes without ever splitting a rune or producing invalid
// UTF-8. The truncation marker counts against the limit.
func truncateBytes(s string, max int) string {
	if max < 0 {
		max = 0
	}
	if len(s) <= max {
		return s
	}

	markerBytes := len(truncationMarker)
	if max < markerBytes {
		// No room for content plus the multi-byte marker. Never slice the marker itself
		// (that would emit invalid UTF-8); fall back to ASCII dots. Caps this small do not
		// occur in production; the smallest is maxContainerID.
		return strings.Repeat(".", max)
	}

	cut := max - markerBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + truncationMarker
}

// isCleanASCIIOrUTF8 reports whether s can be returned untouched: valid UTF-8 and free
// of ASCII control characters. utf8.ValidString is allocation-free and SIMD-assisted.
func isCleanASCIIOrUTF8(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c == 0x7f {
			return false
		}
	}
	return utf8.ValidString(s)
}
