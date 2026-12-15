package dock

import "slices"

// Protocol revisions that dock speaks. A legacy client opens with initialize
// and negotiates one of the first three; a client of the current revision,
// 2026-07-28, sends the version in every request's _meta and needs no
// handshake.
const (
	Version20250326 = "2025-03-26"
	Version20250618 = "2025-06-18"
	Version20251125 = "2025-11-25"
	Version20260728 = "2026-07-28"
)

// legacyVersions are negotiated by initialize, newest first.
var legacyVersions = []string{Version20251125, Version20250618, Version20250326}

// Versions returns the supported protocol revisions, newest first.
func Versions() []string {
	return []string{Version20260728, Version20251125, Version20250618, Version20250326}
}

func supported(v string) bool { return v == Version20260728 || slices.Contains(legacyVersions, v) }

// isModern reports whether v is served statelessly, with per-request _meta.
func isModern(v string) bool { return v >= Version20260728 }

// allowsBatch reports whether v accepts JSON-RPC batches: only 2025-03-26.
func allowsBatch(v string) bool { return v == Version20250326 }

// hasStructured reports whether v knows title, outputSchema and
// structuredContent.
func hasStructured(v string) bool { return v >= Version20250618 }

// hasIcons reports whether v knows icons on tools and implementations.
func hasIcons(v string) bool { return v >= Version20251125 }

// negotiate picks the legacy revision answered to an initialize request: the
// requested one when dock supports it, otherwise the newest legacy one.
func negotiate(requested string) string {
	if slices.Contains(legacyVersions, requested) {
		return requested
	}
	return legacyVersions[0]
}
