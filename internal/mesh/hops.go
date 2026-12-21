// Package mesh is the hop-budget relay the epb_test_* applications share.
//
// The contract lives in the end_point_blank_deploy repository, at
// docs/superpowers/specs/2026-09-08-hop-budget-contract.md. Its parse table is
// the specification; this package is the Go transcription of it, and it must
// agree with the other epb_test_* applications byte for byte on the wire.
package mesh

import "strings"

const (
	// HopsHeader carries the budget, in and out.
	HopsHeader = "X-EPB-Test-Hops"
	// RunHeader carries the opaque run identifier, in and out.
	RunHeader = "X-EPB-Test-Run"
	// MaxHops is the most hops any request may carry: 12 laps of a five-node
	// ring.
	MaxHops = 64

	// asciiWhitespace is exactly what the contract trims: " \t\n\r\v\f", and
	// nothing else. strings.TrimSpace would also eat U+00A0 and the rest of
	// the Unicode space class, accepting a value the contract calls junk.
	asciiWhitespace = " \t\n\r\v\f"
)

// ParseHops is the hop budget a request carries: 0 unless the header is a
// base-10 integer greater than zero, and never more than MaxHops.
//
// values is every line of the header, as http.Header.Values returns it. A
// header sent twice behaves as if folded into one comma-separated value, so
// only the first line counts, and only up to its first comma.
//
// The value is matched against [0-9]+ before it is converted, because none of
// strconv's conversions implement the contract: Atoi accepts "+4", ParseUint
// accepts "4_0" under base 0 and overflows on a long digit string. An
// overflowing digit string is still a budget that was asked for, so it clamps
// to MaxHops rather than falling through to 0: a typo must not become a
// silent stop.
//
// A missing header means 0, "answer and call nobody", never "unlimited". That
// default is the whole safety property.
func ParseHops(values []string) int {
	if len(values) == 0 {
		return 0
	}
	first, _, _ := strings.Cut(values[0], ",")
	candidate := strings.Trim(first, asciiWhitespace)
	if candidate == "" {
		return 0
	}
	for i := 0; i < len(candidate); i++ {
		if candidate[i] < '0' || candidate[i] > '9' {
			return 0
		}
	}

	// Accumulate by hand and stop as soon as the clamp is certain, so the
	// digit string's length can never overflow anything.
	n := 0
	for i := 0; i < len(candidate); i++ {
		n = n*10 + int(candidate[i]-'0')
		if n >= MaxHops {
			return MaxHops
		}
	}
	return n
}

// RunID is the run identifier a request carries, and whether there is one to
// forward.
//
// It is forwarded verbatim, never modified and never generated, so unlike the
// budget it is not trimmed, not validated and not split on a comma: an
// identifier may legitimately contain one. The one choice to make is a header
// sent twice, where the first line wins, as it does for the budget. An empty
// value is no value: an absent identifier forwards nothing, rather than an
// empty header.
func RunID(values []string) (string, bool) {
	if len(values) == 0 || values[0] == "" {
		return "", false
	}
	return values[0], true
}
