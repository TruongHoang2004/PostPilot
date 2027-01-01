package credentials_test

import (
	"os"
	"strings"
	"testing"
)

// A process that exits without waiting for Close can lose a refresh token the platform has just replaced, and one that does
// not wait for Stop cuts running posts without storing how they ended. Close itself is
// tested in internal/database; this pins the order of the shutdown steps in each main.
func TestBothProcessesWaitForTheCredentialService(t *testing.T) {
	for name, steps := range map[string][]string{
		"worker": {"credentials.New(", "<-ctx.Done()", "proc.Stop()", "creds.Close("},
		"api":    {"credentials.New(", "<-ctx.Done()", "creds.Close(", "proc.Stop()", "httpSrv.Shutdown(", "<-runsEnded", "<-credsClosed"},
	} {
		source, err := os.ReadFile("../../../cmd/" + name + "/main.go")
		if err != nil {
			t.Fatal(err)
		}
		rest := string(source)
		if n := strings.Count(rest, "credentials.New("); n != 1 {
			t.Errorf("cmd/%s builds %d credential services, want one", name, n)
		}
		for _, step := range steps {
			_, after, ok := strings.Cut(rest, step)
			if !ok {
				t.Fatalf("cmd/%s: %q is missing or out of order", name, step)
			}
			rest = after
		}
	}
}
