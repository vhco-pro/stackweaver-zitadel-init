// Copyright (c) 2026 VH & Co BV. Licensed under the Business Source License 1.1. See LICENSE for details.

package envfile

import (
	"maps"
	"testing"
)

func TestGenerated(t *testing.T) {
	got := Generated([]byte("# comment\n\n#A=x\nA=first\nexport A = \"a=b c\" \r\nA=\nB=''\nC=x # y\nnot an assignment\n"))
	want := map[string]string{"A": `"a=b c"`, "C": "x # y"}
	if !maps.Equal(got, want) {
		t.Errorf("Generated = %q, want %q", got, want)
	}
}

// The wanted values are the output of `docker compose config` (v5.8.1) for the same lines.
func TestCompose(t *testing.T) {
	got := Compose([]byte("A= # unused\nB=x # c\nC=x#c\nD=\"\" # c\nE='q' # c\nF=first\nF=\nG=file-a\n"+
		"export H = v\nI=\"a # b\"\nJ=x\t# tabbed\nK: yaml\n  L=  sp  \n#M=x\n"), []byte("G=\n"))
	want := map[string]string{
		"A": "# unused", "B": "x", "C": "x#c", "D": "", "E": "q", "F": "", "G": "",
		"H": "v", "I": "a # b", "J": "x\t# tabbed", "K": "yaml", "L": "sp",
	}
	if !maps.Equal(got, want) {
		t.Errorf("Compose = %q, want %q", got, want)
	}
}
