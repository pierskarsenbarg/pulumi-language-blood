// Command pulumi-language-blood is the Pulumi language host for Blood. The Pulumi CLI starts it.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"

	"github.com/pulumi/pulumi/sdk/v3/go/common/util/cmdutil"
	"github.com/pulumi/pulumi/sdk/v3/go/common/util/logging"
	"github.com/pulumi/pulumi/sdk/v3/go/common/util/rpcutil"
	pulumirpc "github.com/pulumi/pulumi/sdk/v3/proto/go"
	"google.golang.org/grpc"

	"github.com/pierskarsenbarg/pulumi-language-blood/internal/host"
)

func main() {
	flag.String("tracing", "", "Accepted for compatibility; tracing isn't supported")
	showVersion := flag.Bool("version", false, "Print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(host.Version)
		return
	}
	logging.InitLogging(false, 0, false)

	h := host.New(flag.Arg(0), rpcutil.ProcessRunToken())
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)
	cancel := make(chan bool)
	go func() {
		select {
		case <-interrupt:
		case <-h.Done():
		}
		close(cancel)
	}()

	auth, err := rpcutil.AuthServerInterceptorsFromEnv()
	if err != nil {
		cmdutil.Exit(err)
	}
	handle, err := rpcutil.ServeWithOptions(rpcutil.ServeOptions{
		Cancel:  cancel,
		Init:    func(srv *grpc.Server) error { pulumirpc.RegisterLanguageRuntimeServer(srv, h); return nil },
		Options: auth,
	})
	if err != nil {
		cmdutil.Exit(fmt.Errorf("could not start the language host: %w", err))
	}
	fmt.Printf("%d\n", handle.Port) // the CLI reads the port from here
	if err := <-handle.Done; err != nil {
		cmdutil.Exit(fmt.Errorf("the language host stopped: %w", err))
	}
}
