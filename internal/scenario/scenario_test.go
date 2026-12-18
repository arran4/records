package scenario_test

import (
	"context"
	"os"
	"testing"

	"github.com/arran4/records/internal/scenario"
)

func TestDogfoodScenarioApplyAndVerify(t *testing.T) {
	ctx := context.Background()
	ar, err := scenario.LoadDefaultDogfood()
	if err != nil {
		t.Fatalf("LoadDefaultDogfood: %v", err)
	}
	loaded, err := scenario.Apply(ctx, ar)
	if err != nil {
		t.Fatalf("Apply dogfood: %v", err)
	}
	tmpDir := loaded.TempDir
	defer loaded.Cleanup()

	if err := loaded.Verify(ctx); err != nil {
		t.Fatalf("Verify dogfood: %v", err)
	}
	if _, err := os.Stat(tmpDir); err != nil {
		t.Fatalf("expected temp dir %s to exist before Cleanup: %v", tmpDir, err)
	}
	loaded.Cleanup()
	if _, err := os.Stat(tmpDir); !os.IsNotExist(err) {
		t.Fatalf("expected temp dir %s removed after Cleanup", tmpDir)
	}
}

func TestValidateLoopbackAddr(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:8080", "127.0.0.1:0", "localhost:9000", "[::1]:8080"} {
		if err := scenario.ValidateLoopbackAddr(ok); err != nil {
			t.Fatalf("expected %q allowed, got %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0:8080", ":8080", "192.168.1.10:8080"} {
		if err := scenario.ValidateLoopbackAddr(bad); err == nil {
			t.Fatalf("expected %q rejected as non-loopback", bad)
		}
	}
}
