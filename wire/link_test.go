package wire

import "testing"

func TestHasLink(t *testing.T) {
	for _, s := range []string{"see https://example.com/x", "HTTP://A.B", "at www.example.com.", "(https://x)"} {
		if !HasLink(s) {
			t.Error("missed:", s)
		}
	}
	for _, s := range []string{"the http:// prefix", "wwwx.com", "example dot com", "v1.2"} {
		if HasLink(s) {
			t.Error("no link in:", s)
		}
	}
}
