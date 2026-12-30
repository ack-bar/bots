package kit

import (
	"strings"
	"testing"
)

func TestLongQuotesAreDropped(t *testing.T) {
	report := "It broke: " + strings.Repeat("abcdefghij", 10) + " and more"
	if got := Field(report, report, 300); got != "" {
		t.Error(got)
	}
	if got := Field("It broke.", report, 300); got != "It broke." {
		t.Error(got)
	}
}
