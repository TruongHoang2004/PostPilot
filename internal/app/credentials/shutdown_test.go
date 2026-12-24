package credentials_test

import (
	"os"
	"strings"
	"testing"
)

// A process that exits without waiting for Close can lose a refresh token the platform has just replaced. Close itself is
// tested in internal/database; this pins the order of the shutdown steps in each main.
func TestBothProcessesWaitForTheCredentialService(t *testing.T) {
	for name, steps := range map[string][]string{
		"worker": {"credentials.New(", "<-ctx.Done()", "wg.Wait()", "creds.Close("},
		"api":    {"credentials.New(", "<-ctx.Done()", "creds.Close(", "httpSrv.Shutdown(", "<-credsClosed"},
	} {
		source, err := os.ReadFile("../../../cmd/" + name + "/main.go")
		if err != nil {
			t.Fatal(err)
		}
		rest := string(source)
		for _, step := range steps {
			_, after, ok := strings.Cut(rest, step)
			if !ok {
				t.Fatalf("cmd/%s: %q is missing or out of order", name, step)
			}
			rest = after
		}
		if strings.Contains(rest, "credentials.New(") {
			t.Errorf("cmd/%s builds more than one credential service", name)
		}
	}
}
