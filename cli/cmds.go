// Package cli implements the abs-mcp command line interface: the cobra commands, flag and config handling, and the MCP server exposing Audiobookshelf
// library tools to AI clients.
package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/katbyte/abs-mcp/tools"
	"github.com/katbyte/go-kt/text"
	"github.com/katbyte/go-kt/version"
	"github.com/spf13/cobra"
)

// connection fills the settings, then refuses to start a command that talks to the server without an address and a key, before anything is asked.
func (f *FlagData) connection(cmd *cobra.Command) error {
	if err := f.load(cmd); err != nil {
		return err
	}

	if f.Server == "" {
		return errors.New("server parameter can't be empty")
	}
	if f.Token == "" {
		return errors.New("token parameter can't be empty")
	}

	return nil
}

func Make() *cobra.Command {
	root := &cobra.Command{
		Use:   "abs-mcp [command]",
		Short: "abs-mcp is an MCP server and CLI for curating an Audiobookshelf library",
		Long: `An MCP server (and CLI) for curating an Audiobookshelf library: search, inspect,
audit and fix metadata, and manage listening progress, collections, playlists and podcasts
from an AI client such as Claude Code.
Complete documentation is available at https://github.com/katbyte/abs-mcp`,
		RunE: func(_ *cobra.Command, _ []string) error {
			fmt.Println("Run \"abs-mcp help\" for more information about available abs-mcp commands.")
			return nil
		},
	}

	f := configureFlags(root)

	root.AddCommand(&cobra.Command{
		Use:           "version",
		Short:         "Print the version number of abs-mcp",
		Long:          `Print the version number of abs-mcp`,
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		Run: func(cmd *cobra.Command, _ []string) {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "abs-mcp "+version.Version)
		},
	})

	root.AddCommand(&cobra.Command{
		Use:   "tools",
		Short: "List the tools and toolsets, and what the current flags would register",
		Long: `Lists every tool abs-mcp would register with the current flags, grouped by toolset,
with its kind (read, write or delete) and what it does.

Needs no server: it reports what would be registered, not what a server accepts.

  abs-mcp tools                                      # the default set (core)
  abs-mcp tools --toolsets all                       # every tool that reads
  abs-mcp tools --toolsets all --enable-write        # and every one that writes, but the deletes
  abs-mcp tools --toolsets curation --enable-write   # audits and the tools that fix what they find
  abs-mcp tools --toolsets all --enable-write --ask  # each write asked about first
  abs-mcp tools -q                                   # names only`,
		Args:          cobra.NoArgs,
		PreRunE:       func(cmd *cobra.Command, _ []string) error { return f.load(cmd) },
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			out := cmd.OutOrStdout()
			quiet, _ := cmd.Flags().GetBool("quiet")

			opts, err := f.ToolOptions()
			if err != nil {
				return err
			}
			list, err := tools.Describe(opts)
			if err != nil {
				return err
			}

			if quiet {
				for _, t := range list {
					_, _ = fmt.Fprintln(out, t.Name)
				}
				return nil
			}

			byset := map[string][]tools.ToolInfo{}
			for _, t := range list {
				byset[t.Toolset] = append(byset[t.Toolset], t)
			}
			order := []string{"core", "curation", "listening", "podcasts", "organise", "admin"}
			counts := map[string]int{}
			asks := 0
			for _, t := range list {
				counts[t.Kind]++
				if t.Asks {
					asks++
				}
			}

			// a tool that asks the person first says so beside its kind
			width := 6
			if asks > 0 {
				width = 12
			}

			for _, set := range order {
				in := byset[set]
				if len(in) == 0 {
					continue
				}
				_, _ = fmt.Fprintf(out, "\n%s (%d)\n", set, len(in))
				for _, t := range in {
					kind := t.Kind
					if t.Asks {
						kind += ", asks"
					}
					_, _ = fmt.Fprintf(out, "  %-26s %-*s %s\n", t.Name, width, kind, text.FirstSentence(t.Description))
				}
			}
			_, _ = fmt.Fprintf(out, "\n%d tools: %d read, %d write, %d delete\n",
				len(list), counts["read"], counts["write"], counts["delete"])
			if asks > 0 {
				_, _ = fmt.Fprintf(out, "%d ask the person at the client before each call (--ask)\n", asks)
			}
			switch {
			case !opts.EnableWrite:
				_, _ = fmt.Fprintln(out, "tools that write or delete are hidden; --enable-write registers the writes, and --enable-delete beside it the deletes")
			case !opts.EnableDelete:
				_, _ = fmt.Fprintln(out, "delete tools are hidden; --enable-delete registers them")
			}
			_, _ = fmt.Fprintf(out, "\ntoolsets: all, %s\n", strings.Join(tools.ToolsetNames(), ", "))
			_, _ = fmt.Fprintf(out, "families: %s\n", strings.Join(tools.FamilyNames(), ", "))
			_, _ = fmt.Fprintf(out, "select with --toolsets / ABS_TOOLSETS; core is always included. "+
				"Default is %s - use --toolsets all for every tool.\n", strings.Join(DefaultToolsets, ","))

			return nil
		},
	})
	if c, _, err := root.Find([]string{"tools"}); err == nil {
		c.Flags().BoolP("quiet", "q", false, "print tool names only")
	}

	root.AddCommand(&cobra.Command{
		Use:           "info",
		Short:         "Check connectivity and print server info",
		Long:          `Connects to the configured Audiobookshelf server and prints its version, the API key's user, and the libraries visible to it.`,
		Args:          cobra.NoArgs,
		PreRunE:       func(cmd *cobra.Command, _ []string) error { return f.connection(cmd) },
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			out := cmd.OutOrStdout()

			gen, err := f.NewClient()
			if err != nil {
				return err
			}

			status, err := gen.ServerGetStatus(cmd.Context())
			if err != nil {
				return err
			}
			about, err := status.Record()
			if err != nil {
				return err
			}

			got, err := gen.MeGetCurrentUser(cmd.Context())
			if err != nil {
				return err
			}
			me, err := got.Record()
			if err != nil {
				return err
			}

			found, err := gen.LibraryFindAll(cmd.Context())
			if err != nil {
				return err
			}
			libs, err := found.Record()
			if err != nil {
				return err
			}

			_, _ = fmt.Fprintf(out, "audiobookshelf %s at %s — user %s (%s)\n", about.ServerVersion, gen.Client.BaseURL, me.Username, me.Type)
			for _, l := range libs.Libraries {
				_, _ = fmt.Fprintf(out, "  library %q (%s) id %s\n", l.Name, l.MediaType, l.Id)
			}
			return nil
		},
	})

	root.AddCommand(serveCmd(f))

	return root
}
