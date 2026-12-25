package main

import (
	"slices"
	"testing"
)

func TestNormalizeLauncherArgs(t *testing.T) {
	const uri = "yue://install-skill?slug=weekly&targets=codex"
	for _, tc := range []struct{ args, want []string }{
		{nil, []string{"gui"}},
		{[]string{"-psn_0_123"}, []string{"gui"}},
		{[]string{"-psn_0_123", uri}, []string{uri}},
		{[]string{"open-uri", uri, "-psn_123"}, []string{"open-uri", uri}},
		{[]string{"-psn_123", "--check"}, []string{"--check"}},
	} {
		if got := normalizeLauncherArgs(tc.args); !slices.Equal(got, tc.want) {
			t.Errorf("%v -> %v, want %v", tc.args, got, tc.want)
		}
	}
}
