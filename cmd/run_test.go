package cmd

import (
	"testing"

	"cworker/pkg/protocol"
)

func TestRunUserFlagParsing(t *testing.T) {
	prevUser := runUser
	prevChanged := runCmd.Flags().Lookup("user").Changed
	t.Cleanup(func() {
		runUser = prevUser
		runCmd.Flags().Lookup("user").Changed = prevChanged
	})

	tests := []struct {
		name     string
		args     []string
		wantUser string
		wantPos  []string
	}{
		{
			name:     "default omits user",
			args:     []string{"echo", "hi"},
			wantUser: "",
			wantPos:  []string{"echo", "hi"},
		},
		{
			name:     "bare --user uses wildcard without swallowing command",
			args:     []string{"--user", "whoami"},
			wantUser: protocol.ActiveUserSession,
			wantPos:  []string{"whoami"},
		},
		{
			name:     "--user=name sets explicit user",
			args:     []string{"--user=Carrot", "whoami"},
			wantUser: "Carrot",
			wantPos:  []string{"whoami"},
		},
		{
			name:     "--user with -- separator",
			args:     []string{"--user", "--", "git", "status"},
			wantUser: protocol.ActiveUserSession,
			wantPos:  []string{"git", "status"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runUser = ""
			fs := runCmd.Flags()
			fs.Lookup("user").Changed = false
			if err := fs.Parse(tc.args); err != nil {
				t.Fatalf("parse(%v) failed: %v", tc.args, err)
			}
			if err := validateRunUserFlag(fs.Changed("user"), runUser); err != nil {
				t.Fatalf("validateRunUserFlag failed: %v", err)
			}
			if runUser != tc.wantUser {
				t.Fatalf("got runUser=%q, want %q", runUser, tc.wantUser)
			}
			pos := fs.Args()
			if len(pos) != len(tc.wantPos) {
				t.Fatalf("got positional args %v, want %v", pos, tc.wantPos)
			}
			for i := range pos {
				if pos[i] != tc.wantPos[i] {
					t.Fatalf("arg[%d]=%q, want %q", i, pos[i], tc.wantPos[i])
				}
			}
		})
	}

	t.Run("explicit empty or whitespace --user is rejected", func(t *testing.T) {
		for _, raw := range [][]string{
			{"--user=", "whoami"},
			{"--user=   ", "whoami"},
		} {
			runUser = ""
			fs := runCmd.Flags()
			fs.Lookup("user").Changed = false
			if err := fs.Parse(raw); err != nil {
				t.Fatalf("parse(%v) failed: %v", raw, err)
			}
			if err := validateRunUserFlag(fs.Changed("user"), runUser); err == nil {
				t.Fatalf("expected error for %v, got nil", raw)
			}
		}
	})
}
