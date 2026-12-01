package snapshot

import "testing"

func TestMatcherBytesWorstCase(t *testing.T) {
	// Review section 3: 31 views x 128 prefixes = 3,968 prefixes, 7,937 boundaries.
	if got := matcherBytes(3968, 0); got != 7937*5 { // about 40 KB
		t.Fatalf("IPv4 worst case %d", got)
	}
	if got := matcherBytes(0, 3968); got != 7937*17 { // about 135 KB
		t.Fatalf("IPv6 worst case %d", got)
	}
	if matcherBytes(0, 0) != 0 || matcherBytes(1, 1) != 3*5+3*17 {
		t.Fatal("matcher estimate wrong for small tables")
	}
}
