package main

import "testing"

func TestRemoteLoginNeverLaunchesBrowser(t *testing.T) {
	t.Setenv("DISPLAY", ":0")
	for _, key := range []string{"SSH_TTY", "SSH_CONNECTION", "SSH_CLIENT"} {
		t.Setenv(key, "remote")
		if browserCommand() != "" {
			t.Fatal(key)
		}
		t.Setenv(key, "")
	}
	if browserCommand() == "" {
		t.Fatal("missing local browser opener")
	}
}
