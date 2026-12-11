package ui

import (
	"os"
	"testing"
)

func TestColors_NO_COLOROnTerminal(t *testing.T) {
	pty, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pty.Close()

	for _, value := range []string{"", "0"} {
		t.Setenv("NO_COLOR", value)
		if got, want := NewColors(pty).Enabled(), value == ""; got != want {
			t.Errorf("NO_COLOR=%q on a terminal: Enabled() = %t, want %t", value, got, want)
		}
	}
}
