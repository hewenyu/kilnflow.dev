package logstore

import "testing"

func TestStripANSIHandlesOSC(t *testing.T) {
	t.Parallel()
	in := "a\x1b]0;title\x07b\x1b]8;;https://example.com\x1b\\link\x1b]8;;\x1b\\c\x1b[31mred\x1b[0m"
	want := "ablinkcred"
	if got := stripANSI(in); got != want {
		t.Fatalf("stripANSI = %q, want %q", got, want)
	}
}
