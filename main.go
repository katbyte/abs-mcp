// Package main implements abs-mcp, an MCP server and CLI for curating an Audiobookshelf library.
package main

import (
	"os"

	"github.com/gookit/color"
	"github.com/katbyte/abs-mcp/cli"
	"github.com/katbyte/go-kt/clog"
)

func main() {
	// the log level comes from ABS_LOG; read it once here, before anything logs
	clog.SetLevelFromEnv("ABS_LOG")

	if err := cli.Make().Execute(); err != nil {
		clog.Log.Error(color.Sprintf("<red>abs-mcp:</> %v", err))

		os.Exit(1)
	}

	os.Exit(0)
}
