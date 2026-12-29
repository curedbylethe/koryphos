package main

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestVersionCommands(t *testing.T) {
	data, err := os.ReadFile("../../VERSION")
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("{\"version\":%q}\n", strings.TrimSpace(string(data)))
	for _, command := range []string{"version", "--version"} {
		t.Run(command, func(t *testing.T) {
			code, stdout, stderr := invoke(terminalAPI{}, command)
			if code != 0 || stdout != want || stderr != "" {
				t.Fatalf("%s = (%d, %q, %q), want (0, %q, empty stderr)", command, code, stdout, stderr, want)
			}
		})
	}
}
