package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/AbrahamCete/natura2000-cli/internal/cli"
	"github.com/AbrahamCete/natura2000-cli/internal/iepnb"
	"github.com/AbrahamCete/natura2000-cli/internal/mcp"
)

var version = ""

func resolveVersion() string {
	if v := strings.TrimSpace(version); v != "" {
		return v
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := strings.TrimSpace(bi.Main.Version); v != "" && v != "(devel)" {
			return v
		}
		var rev, ts string
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.time":
				ts = s.Value
			}
		}
		if len(rev) >= 12 {
			if parsed, err := time.Parse(time.RFC3339, ts); err == nil {
				return fmt.Sprintf("v0.0.0-%s-%s", parsed.UTC().Format("20060102150405"), rev[:12])
			}
			return rev[:12]
		}
	}
	return "dev"
}

func runMain(ctx context.Context, args []string, lookupEnv func(string) (string, bool), stdin io.Reader, stdout, stderr io.Writer) int {
	var opts []iepnb.ClientOption
	// Fail closed when NATURA2000_BASE_URL is explicitly set (even if blank/whitespace).
	if envURL, present := lookupEnv("NATURA2000_BASE_URL"); present {
		validated, err := iepnb.ValidateLoopbackBaseURL(envURL)
		if err != nil {
			return cli.WriteErrorContext(ctx, stderr, cli.EffectiveHumanFlag(args), err)
		}
		opts = append(opts, iepnb.WithBaseURL(validated))
	}

	ver := resolveVersion()
	app := &cli.App{
		Version: ver,
		Client:  iepnb.NewClient(opts...),
		Stdin:   stdin,
		Stdout:  stdout,
		Stderr:  stderr,
		RunMCP: func(ctx context.Context, c *iepnb.Client, in io.Reader, out io.Writer) error {
			return mcp.ServeStdio(ctx, c, ver, in, out)
		},
	}
	return app.Run(ctx, args)
}

func main() {
	initPipeSignals()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Restore default signal disposition immediately after the first signal so a repeated
	// SIGTERM/SIGINT terminates the process even if a write syscall is blocked.
	go func() {
		<-ctx.Done()
		stop()
	}()

	os.Exit(runMain(ctx, os.Args[1:], os.LookupEnv, os.Stdin, os.Stdout, os.Stderr))
}
