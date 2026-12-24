package util

import "testing"

func TestIsRandName(t *testing.T) {
	for name, want := range map[string]bool{
		RandName():                           true,
		"/" + RandName():                     true,
		"/dockwatch":                         false,
		"":                                   false,
		"/dockwatch-dockwatch-1-abcdefghijk": false,
	} {
		if got := IsRandName(name); got != want {
			t.Errorf("IsRandName(%q) = %v, want %v", name, got, want)
		}
	}
}
