package credentials_test

import (
	"os"
	"strings"
	"testing"
)

// A process that exits without Close can lose a refresh token the platform has just replaced.
func TestBothProcessesCloseTheCredentialService(t *testing.T) {
	for _, name := range []string{"api", "worker"} {
		source, err := os.ReadFile("../../../cmd/" + name + "/main.go")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(source), "credentials.New(") != 1 || !strings.Contains(string(source), "creds.Close(") {
			t.Errorf("cmd/%s must build one credential service and close it", name)
		}
	}
}
