package query

import (
	"context"
	"testing"
)

func TestWithExpandedCountsOnlyForExpansionOption(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"", false},
		{"%24filter=Name%20eq%20%27expand%20count%27", false},
		{"%24count=true&%24expand=Items", false},
		{"%24expand=Items%28%24count%3Dtrue%29", true},
		{"expand=Items(COUNT=true;TOP=0)", true},
		{"%24%65xpand=Items%28%24%63ount%3Dtrue%29", true},
	} {
		got := ExpandedCountsFromContext(WithExpandedCounts(context.Background(), tc.raw)) != nil
		if got != tc.want {
			t.Errorf("%q: count state = %t, want %t", tc.raw, got, tc.want)
		}
	}
}
