// Package tests runs Pulumi's language conformance suite against the Blood language host.
package tests

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/common/util/rpcutil"
	pulumirpc "github.com/pulumi/pulumi/sdk/v3/proto/go"
	testingrpc "github.com/pulumi/pulumi/sdk/v3/proto/go/testing"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/pierskarsenbarg/pulumi-language-blood/internal/codegen"
	"github.com/pierskarsenbarg/pulumi-language-blood/internal/host"
)

// TestMain makes the suite refuse calls that don't carry the engine's token.
func TestMain(m *testing.M) {
	_ = os.Setenv("PULUMI_GRPC_AUTH", "require")
	rpcutil.ProcessRunToken()
	os.Exit(m.Run())
}

func startEngine(t *testing.T) (string, testingrpc.LanguageTestClient) {
	binary := filepath.Join(t.TempDir(), "pulumi-test-language")
	out, err := exec.Command("go", "build", "-o", binary, "github.com/pulumi/pulumi/pkg/v3/testing/pulumi-test-language").CombinedOutput()
	require.NoError(t, err, string(out))

	cmd := exec.Command(binary)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	if testing.Verbose() {
		cmd.Stderr = os.Stderr
	}
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	address, err := io.ReadAll(stdout)
	require.NoError(t, err)

	conn, err := grpc.NewClient(string(address), append(rpcutil.AuthDialOptions(rpcutil.ProcessRunToken()),
		grpc.WithTransportCredentials(insecure.NewCredentials()), rpcutil.GrpcChannelOptions())...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return string(address), testingrpc.NewLanguageTestClient(conn)
}

func TestConformance(t *testing.T) {
	if testing.Short() {
		t.Skip("the conformance suite compiles a program for each test")
	}
	if _, err := exec.LookPath("blood"); err != nil {
		t.Skip("the conformance suite needs the `blood` command")
	}
	engineAddress, engine := startEngine(t)
	list, err := engine.GetLanguageTests(t.Context(), &testingrpc.GetLanguageTestsRequest{})
	require.NoError(t, err)

	cancel := make(chan bool)
	handle, err := rpcutil.ServeWithOptions(rpcutil.ServeOptions{
		Init: func(srv *grpc.Server) error {
			pulumirpc.RegisterLanguageRuntimeServer(srv, host.New(engineAddress, rpcutil.ProcessRunToken()))
			return nil
		},
		Cancel:  cancel,
		Options: rpcutil.AuthServerInterceptors(rpcutil.ProcessRunToken(), rpcutil.AuthModeRequire),
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		close(cancel)
		require.NoError(t, <-handle.Done)
	})

	// Set CONFORMANCE_DIR to keep the generated programs.
	root := os.Getenv("CONFORMANCE_DIR")
	if root == "" {
		root = t.TempDir()
	}
	prepare, err := engine.PrepareLanguageTests(t.Context(), &testingrpc.PrepareLanguageTestsRequest{
		LanguagePluginName:   "blood",
		LanguagePluginTarget: handleAddress(handle.Port),
		TemporaryDirectory:   root,
		SnapshotDirectory:    "testdata",
		CoreSdkDirectory:     "../sdk/pulumi",
		CoreSdkVersion:       codegen.CoreVersion,
		SnapshotEdits: []*testingrpc.PrepareLanguageTestsRequest_Replacement{{
			Path: "(.+/)?pulumi-sdks\\.json", Pattern: root + "/", Replacement: "/ROOT/",
		}},
	})
	require.NoError(t, err)

	for _, name := range list.Tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for prefix, why := range unsupported {
				if name == prefix || strings.HasSuffix(prefix, "-") && strings.HasPrefix(name, prefix) {
					if os.Getenv("CONFORMANCE_ALL") == "" {
						t.Skip(why)
					}
				}
			}
			result, err := engine.RunLanguageTest(t.Context(), &testingrpc.RunLanguageTestRequest{Token: prepare.Token, Test: name})
			require.NoError(t, err)
			for _, m := range result.Messages {
				t.Log(m)
			}
			if !result.Success {
				t.Logf("stdout: %s", result.Stdout)
				t.Logf("stderr: %s", result.Stderr)
				t.Fail()
			}
		})
	}
}
