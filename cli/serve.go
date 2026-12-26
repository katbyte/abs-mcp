package cli

import (
	"github.com/katbyte/abs-mcp/tools"
	"github.com/katbyte/go-kt/clog"
	"github.com/katbyte/go-kt/mcp/server"
	"github.com/katbyte/go-kt/version"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
)

func serveCmd(f *FlagData) *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "Run the MCP server (stdio by default, HTTP with --listen)",
		Long: `Runs the MCP server for AI clients such as Claude Code.

Without --listen it speaks MCP over stdio: register it in .mcp.json with the ABS_*
environment variables set. With --listen (ABS_LISTEN, e.g. :8080) it serves the
Streamable HTTP transport at /mcp instead, for an always-on deployment such as the
docker-compose.yml in this repo. --auth-token (ABS_AUTH_TOKEN) is then required, and
clients must send "Authorization: Bearer <token>"; to serve with no token at all, which
lets anyone who can reach the port use every tool, say so with --allow-no-auth
(ABS_ALLOW_NO_AUTH=true).

Every tool only reads unless --enable-write (ABS_ENABLE_WRITE=true) is given; the
tools that delete need --enable-delete as well.

With --ask (ABS_ASK=true), each call of a tool that changes or deletes asks the person
at the client first. It loads no tool the other flags leave out, so it needs --enable-write.`,
		Args:          cobra.NoArgs,
		PreRunE:       func(cmd *cobra.Command, _ []string) error { return f.connection(cmd) },
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true

			opts, err := f.ToolOptions()
			if err != nil {
				return err
			}
			gen, err := f.NewClient()
			if err != nil {
				return err
			}

			srv := mcp.NewServer(&mcp.Implementation{
				Name:    "audiobookshelf",
				Title:   "Audiobookshelf Library Curator",
				Version: version.Version,
			}, &mcp.ServerOptions{Capabilities: server.FixedTools(), SchemaCache: mcp.NewSchemaCache()})

			registered, err := tools.RegisterAll(srv, gen, opts)
			if err != nil {
				return err
			}
			clog.Log.Infof("registered %d tools", len(registered))

			return server.Run(cmd.Context(), srv, f.Serve)
		},
	}
}
