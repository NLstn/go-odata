package handlers

import "testing"

func TestExactIntegerLexeme(t *testing.T) {
	tests := []struct{ input, want string }{
		{"9007199254740993", "9007199254740993"},
		{"9.007199254740993e15", "9007199254740993"},
		{"-9.223372036854775808e18", "-9223372036854775808"},
		{"-0.000e-10", "0"},
		{"12300e-2", "123"},
		{"1e+3", "1000"},
		{"1.0", "1"},
		{"1e-1", ""},
		{"1.01", ""},
		{"1e+2147483647", ""},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := exactIntegerLexeme(tt.input)
			if tt.want == "" {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
			} else if err != nil || got != tt.want {
				t.Fatalf("got (%q, %v), want %q", got, err, tt.want)
			}
		})
	}
}
