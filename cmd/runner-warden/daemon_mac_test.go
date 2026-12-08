package main

import (
	"slices"
	"testing"

	"github.com/orimovo/runner-warden/internal/config"
)

func TestSiblingVMsShareTheMac(t *testing.T) {
	hs := []config.MacHost{
		{Name: "kyle-mac", Address: "mac.tail", VM: "runner-xcode"},
		{Name: "mac-kscript", Address: "mac.tail:22", VM: "runner-kscript"},
		{Name: "other", Address: "other.tail", VM: "runner-x"},
	}
	if got := siblingVMs(hs, hs[0]); !slices.Equal(got, []string{"runner-kscript"}) {
		t.Fatalf("%v", got)
	}
}
