package main

import (
	"fmt"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/swift1337/membot/internal/mcp"
	"github.com/swift1337/membot/internal/store"
)

const defaultMCPPort = 4222

var cmdMCP = &cobra.Command{
	Use:   "mcp [--server [port]]",
	Short: "Run MCP server over stdin/stdout, or over HTTP with --server",
	Long: "Run MCP server over stdin/stdout.\n\n" +
		"With --server, serve MCP Streamable HTTP at http://127.0.0.1:<port>/mcp instead " +
		fmt.Sprintf("(port defaults to %d).", defaultMCPPort),
	Example: "  membot mcp\n  membot mcp --server\n  membot mcp --server 8080",
	Args:    cobra.MaximumNArgs(1),
	RunE:    runMCP,
}

func runMCP(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	serve := cmd.Flags().Changed("server")

	port, err := cmd.Flags().GetInt("server")
	if err != nil {
		return err
	}

	// --server takes an optional value, so pflag leaves "--server 8080" as a positional arg.
	if len(args) == 1 {
		if !serve {
			return fmt.Errorf("unexpected argument %q", args[0])
		}
		if port, err = strconv.Atoi(args[0]); err != nil {
			return fmt.Errorf("invalid port %q", args[0])
		}
	}
	if serve && (port < 1 || port > 65535) {
		return fmt.Errorf("invalid port %d", port)
	}

	db, err := store.Open(ctx, runtimeConfig.DBPath)
	if err != nil {
		return err
	}
	defer func() {
		_ = db.Close()
	}()

	if serve {
		return mcp.RunHTTP(ctx, db, port)
	}
	return mcp.Run(ctx, db)
}
