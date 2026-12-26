// Package echod is the command tree for the on-device agent.
package echod

import (
	"os"

	"github.com/spf13/cobra"

	"github.com/HuskerMinion/techo5/echod/internal/layout"
)

func newRoot() *cobra.Command {
	root := &cobra.Command{
		Use:   "echod",
		Short: "EchoLocal device agent",
		Long: "echod runs on the Echo Dot and presents it to Home Assistant as an ESPHome\n" +
			"voice satellite. The tools subtree exposes the same hardware access for\n" +
			"diagnostics.",
		SilenceUsage: true,
		Version:      layout.VersionString(),
	}

	root.AddCommand(newRunCmd())
	root.AddCommand(newToolsCmd())
	return root
}

func Execute() {
	// init starts echod from a service definition that passes no arguments, so a bare
	// invocation has to mean "be the agent" rather than print usage and exit.
	if len(os.Args) == 1 {
		os.Args = append(os.Args, "run")
	}
	if err := newRoot().Execute(); err != nil {
		os.Exit(1)
	}
}
