package mesh

import (
	"strings"
	"testing"
)

// The parse table from the hop-budget contract
// (end_point_blank_deploy/docs/superpowers/specs/2026-09-08-hop-budget-contract.md).
// Each row is a value some language's integer conversion gets wrong; Go's
// strconv.Atoi accepts "+4" and "-1" and ParseUint overflows on a long digit
// string, so none of them is used on the raw value.
func TestParseHops(t *testing.T) {
	cases := []struct {
		name   string
		values []string
		want   int
	}{
		{"absent", nil, 0},
		{"empty", []string{""}, 0},
		{"whitespace only", []string{" \t "}, 0},
		{"abc", []string{"abc"}, 0},
		{"decimal", []string{"1.5"}, 0},
		{"hex", []string{"0x4"}, 0},
		{"plus sign", []string{"+4"}, 0},
		{"word", []string{"four"}, 0},
		{"negative", []string{"-1"}, 0},
		{"large negative", []string{"-100"}, 0},
		{"zero", []string{"0"}, 0},
		{"zeros", []string{"000"}, 0},
		{"trailing junk", []string{"4abc"}, 0},
		{"underscore", []string{"4_0"}, 0},
		{"exponent", []string{"1e3"}, 0},
		{"non-ascii digit", []string{"\u0664"}, 0},
		{"non-breaking space is not trimmed", []string{"\u00a04"}, 0},
		{"one", []string{"1"}, 1},
		{"four", []string{"4"}, 4},
		{"leading zeros", []string{"0004"}, 4},
		{"trimmed", []string{" 4 "}, 4},
		{"every ascii whitespace is trimmed", []string{" \t\n\r\v\f4 \t\n\r\v\f"}, 4},
		{"at the clamp", []string{"64"}, 64},
		{"above the clamp", []string{"65"}, 64},
		{"typo", []string{"1000000"}, 64},
		{"digit string past uint64 clamps, never zero", []string{strings.Repeat("9", 400)}, 64},
		{"digit string past uint64 with leading space", []string{" " + strings.Repeat("9", 400)}, 64},
		{"before the first comma", []string{"4, 8"}, 4},
		{"junk before the first comma", []string{"abc,4"}, 0},
		{"empty before the first comma", []string{",4"}, 0},
		{"repeated header: the first line wins", []string{"4", "8"}, 4},
		{"repeated header: junk first line", []string{"abc", "4"}, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ParseHops(c.values); got != c.want {
				t.Errorf("ParseHops(%q) = %d, want %d", c.values, got, c.want)
			}
		})
	}
}

// The run identifier is not a budget: no trim, no comma split.
func TestRunID(t *testing.T) {
	cases := []struct {
		name   string
		values []string
		want   string
		ok     bool
	}{
		{"absent", nil, "", false},
		{"empty", []string{""}, "", false},
		{"plain", []string{"run-42"}, "run-42", true},
		{"a comma is part of the identifier", []string{"run,42"}, "run,42", true},
		{"not trimmed", []string{" run "}, " run ", true},
		{"first of a repeated header", []string{"a", "b"}, "a", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := RunID(c.values)
			if got != c.want || ok != c.ok {
				t.Errorf("RunID(%q) = (%q, %v), want (%q, %v)", c.values, got, ok, c.want, c.ok)
			}
		})
	}
}
