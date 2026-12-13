package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/gtsteffaniak/docker-agent-desktop/internal/egress"
)

// runEgressCommand implements the hidden "dad egress" subcommands the root
// entrypoint phase uses before dropping privileges:
//
//	dad egress apply   install the DAD_EGRESS ruleset (fail-closed, needs root + CAP_NET_ADMIN)
//	dad egress print   print the ruleset that would be installed, for debugging
//
// It runs before the DAD_TOKEN check in main: applying egress is a boot-time
// kernel operation, not an API operation, and must fail closed with an
// actionable message even if the rest of the configuration is wrong.
func runEgressCommand(args []string, stdout io.Writer) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: dad egress <apply|print>")
	}
	switch args[0] {
	case "apply":
		return egress.Apply(context.Background(), egress.DefaultDeps())
	case "print":
		cfg, err := egress.LoadConfig(os.Getenv, egress.DefaultResolvConf)
		if err != nil {
			return err
		}
		rs, err := egress.BuildRuleset(cfg)
		if err != nil {
			return err
		}
		_, err = io.WriteString(stdout, rs)
		return err
	default:
		return fmt.Errorf("dad egress: unknown subcommand %q (want apply or print)", args[0])
	}
}
