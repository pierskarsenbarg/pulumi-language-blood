package host

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/pierskarsenbarg/pulumi-language-blood/internal/codegen"
)

func TestAddCore(t *testing.T) {
	dir := t.TempDir()
	at := filepath.Join(dir, "sdks", "pulumi")
	stale := filepath.Join(at, "old.blood")
	if err := os.MkdirAll(at, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := addCore(dir); err != nil {
		t.Fatal(err)
	}
	if got := manifestVersion(at); got != codegen.CoreVersion {
		t.Errorf("sdk/pulumi/package.blood is version %q, but CoreVersion is %q", got, codegen.CoreVersion)
	}
	if _, err := os.Stat(filepath.Join(at, "proto", "pulumi", "resource.grpc.blood")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(stale); err == nil {
		t.Error("a file that isn't in the package was kept")
	}
}
