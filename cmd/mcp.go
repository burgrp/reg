package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	wirerest "github.com/burgrp/reg/pkg/wire/rest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
)

func newMCPCmd() *cobra.Command {
	var httpAddr string
	var mode string

	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Start MCP (Model Context Protocol) server",
		Long: `Start an MCP server over stdio or Streamable HTTP.

The MCP server exposes tools for interacting with the registry:
- get_register: Get a register's value and metadata
- list_registers: List all registers with their values
- request_change: Request a value change (only in rw mode)

Requires REGISTRY environment variable to be set (e.g., http://localhost:8080).

By default, the server communicates over stdio using JSON-RPC.
Use --http to listen on a TCP address and serve Streamable HTTP at /mcp.
HTTP has no built-in authentication or TLS; use a trusted network or an
authenticated proxy. Cross-origin browser POST requests are rejected.
The default ro mode exposes only read tools. Use --mode rw to also expose
request_change and allow consumer change requests.

Example:
  export REGISTRY=http://localhost:8080
  reg mcp
  reg mcp --http 127.0.0.1:8081 --mode ro`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if mode != "ro" && mode != "rw" {
				return fmt.Errorf("invalid MCP mode %q (expected ro or rw)", mode)
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return runMCP(ctx, httpAddr, mode == "ro")
		},
	}

	cmd.Flags().StringVar(&httpAddr, "http", "", "Address to listen on for Streamable HTTP at /mcp (stdio if empty)")
	cmd.Flags().StringVar(&mode, "mode", "ro", "Access mode: ro (read-only) or rw (read/write)")

	return cmd
}

func runMCP(ctx context.Context, httpAddr string, readOnly bool) error {
	registryURL := os.Getenv("REGISTRY")
	if registryURL == "" {
		return fmt.Errorf("REGISTRY environment variable not set")
	}
	parsedURL, err := url.Parse(registryURL)
	if err != nil {
		return fmt.Errorf("invalid REGISTRY URL: %w", err)
	}
	if parsedURL.Host == "" || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		return fmt.Errorf("REGISTRY must be an absolute HTTP(S) URL")
	}
	regClient := wirerest.NewConsumerClientWithHTTPClient(registryURL, &http.Client{Timeout: 5 * time.Second})

	server := newMCPServer(regClient, readOnly)

	if httpAddr != "" {
		listener, err := net.Listen("tcp", httpAddr)
		if err != nil {
			return fmt.Errorf("failed to listen for MCP HTTP: %w", err)
		}
		return runMCPHTTP(ctx, listener, server)
	}

	if err := server.Run(ctx, &mcp.StdioTransport{}); err != nil {
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("MCP server error: %w", err)
	}

	return nil
}

func newMCPServer(regClient *wirerest.ConsumerClient, readOnly bool) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "reg-registry",
		Version: "1.0.0",
	}, &mcp.ServerOptions{
		Logger: slog.Default(),
		Capabilities: &mcp.ServerCapabilities{
			Logging: &mcp.LoggingCapabilities{},
			Tools:   &mcp.ToolCapabilities{},
		},
	})

	registerGetTool(server, regClient)
	registerListTool(server, regClient)
	if !readOnly {
		registerRequestChangeTool(server, regClient)
	}

	return server
}

func runMCPHTTP(ctx context.Context, listener net.Listener, server *mcp.Server) error {
	group, ctx := errgroup.WithContext(ctx)
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		Logger:       slog.Default(),
	})
	mux := http.NewServeMux()
	mux.Handle("/mcp", http.NewCrossOriginProtection().Handler(handler))
	httpServer := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext: func(net.Listener) context.Context {
			return ctx
		},
	}

	group.Go(func() error {
		slog.Info("MCP HTTP server listening", "addr", listener.Addr().String(), "path", "/mcp")
		if err := httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("MCP HTTP server error: %w", err)
		}
		return nil
	})
	group.Go(func() error {
		<-ctx.Done()
		slog.Info("shutting down MCP HTTP server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			shutdownErr := fmt.Errorf("failed to shut down MCP HTTP server: %w", err)
			if closeErr := httpServer.Close(); closeErr != nil {
				return errors.Join(shutdownErr, fmt.Errorf("failed to close MCP HTTP server: %w", closeErr))
			}
			return shutdownErr
		}
		return nil
	})
	return group.Wait()
}

// Input structs for tools

type getRegisterArgs struct {
	Name string `json:"name" jsonschema:"The name of the register to get"`
}

type requestChangeArgs struct {
	Name  string `json:"name" jsonschema:"The name of the register to change"`
	Value any    `json:"value" jsonschema:"The requested new value (can be any JSON type)"`
}

type listRegistersArgs struct {
}

// Tool registration functions

func registerGetTool(server *mcp.Server, regClient *wirerest.ConsumerClient) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_register",
		Description: "Get the current value and metadata of a register",
	}, func(ctx context.Context, req *mcp.CallToolRequest, args getRegisterArgs) (*mcp.CallToolResult, any, error) {
		value, err := regClient.GetRegister(ctx, args.Name, 0)
		if err != nil {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: fmt.Sprintf("Error: %v", err)},
				},
				IsError: true,
			}, nil, nil
		}

		if value == nil {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: "Register not found"},
				},
				IsError: true,
			}, nil, nil
		}

		result := fmt.Sprintf("Register: %s\nValue: %v", args.Name, value.Value)
		if len(value.Metadata) > 0 {
			result += fmt.Sprintf("\nMetadata: %v", value.Metadata)
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: result}},
		}, nil, nil
	})
}

func registerListTool(server *mcp.Server, regClient *wirerest.ConsumerClient) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_registers",
		Description: "List all registers with their current values and metadata",
	}, func(ctx context.Context, req *mcp.CallToolRequest, args listRegistersArgs) (*mcp.CallToolResult, any, error) {
		registers, err := regClient.GetRegisters(ctx, nil, 0)
		if err != nil {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: fmt.Sprintf("Failed to read registers: %v", err)},
				},
				IsError: true,
			}, nil, nil
		}

		result := fmt.Sprintf("Found %d registers:\n\n", len(registers))
		for name, reg := range registers {
			result += fmt.Sprintf("• %s = %v\n", name, reg.Value)
			if len(reg.Metadata) > 0 {
				result += fmt.Sprintf("  Metadata: %v\n", reg.Metadata)
			}
		}

		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: result},
			},
		}, nil, nil
	})
}

func registerRequestChangeTool(server *mcp.Server, regClient *wirerest.ConsumerClient) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "request_change",
		Description: "Request a change to a register's value (consumer operation)",
	}, func(ctx context.Context, req *mcp.CallToolRequest, args requestChangeArgs) (*mcp.CallToolResult, any, error) {
		if err := regClient.RequestChange(ctx, args.Name, args.Value); err != nil {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: fmt.Sprintf("Failed to request change: %v", err)},
				},
				IsError: true,
			}, nil, nil
		}

		slog.Info("Change request accepted", "register", args.Name, "value", args.Value)

		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("Change request sent for register '%s' to value: %v\nNote: The actual change depends on the provider's response.", args.Name, args.Value)},
			},
		}, nil, nil
	})
}
