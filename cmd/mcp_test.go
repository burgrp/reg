package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	wirerest "github.com/burgrp/reg/pkg/wire/rest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func startMCPHTTPTestServer(t *testing.T, registryURL string, readOnly bool) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runMCPHTTP(ctx, listener, newMCPServer(wirerest.NewConsumerClient(registryURL), readOnly))
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("MCP HTTP shutdown: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("MCP HTTP server did not stop after cancellation")
		}
	})
	return "http://" + listener.Addr().String()
}

func connectMCPHTTP(t *testing.T, endpoint string) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Errorf("close MCP client: %v", err)
		}
	})
	return session
}

func mcpResultText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	if len(result.Content) != 1 {
		t.Errorf("MCP content = %v, want one text item", result.Content)
		return ""
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Errorf("MCP content type = %T, want text", result.Content[0])
		return ""
	}
	return text.Text
}

func TestMCPHTTPTools(t *testing.T) {
	changes := make(chan map[string]struct {
		Value any `json:"value"`
	}, 2)
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/consumer" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			registers := map[string]any{}
			names := r.URL.Query()["name"]
			if len(names) == 0 || slices.Contains(names, "room.temperature") {
				registers["room.temperature"] = map[string]any{
					"value": 21.5, "metadata": map[string]any{"unit": "celsius"},
				}
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{"registers": registers}); err != nil {
				t.Errorf("encode registry response: %v", err)
			}
		case http.MethodPut:
			var request struct {
				Registers map[string]struct {
					Value any `json:"value"`
				} `json:"registers"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode change request: %v", err)
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			changes <- request.Registers
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer registry.Close()
	endpoint := startMCPHTTPTestServer(t, registry.URL, false)
	sessions := []*mcp.ClientSession{connectMCPHTTP(t, endpoint), connectMCPHTTP(t, endpoint)}

	tools, err := sessions[0].ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"get_register", "list_registers", "request_change"}) {
		t.Fatalf("tools = %v", names)
	}

	for range 2 {
		var group sync.WaitGroup
		for _, session := range sessions {
			group.Go(func() {
				result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
					Name: "get_register", Arguments: map[string]any{"name": "room.temperature"},
				})
				if err != nil {
					t.Errorf("get_register: %v", err)
					return
				}
				text := mcpResultText(t, result)
				if result.IsError || !strings.Contains(text, "Value: 21.5") || !strings.Contains(text, "unit:celsius") {
					t.Errorf("get_register = %q, isError = %v", text, result.IsError)
				}
			})
		}
		group.Wait()
	}

	result, err := sessions[0].CallTool(t.Context(), &mcp.CallToolParams{Name: "list_registers"})
	if err != nil {
		t.Fatal(err)
	}
	if text := mcpResultText(t, result); result.IsError || !strings.Contains(text, "room.temperature = 21.5") {
		t.Errorf("list_registers = %q, isError = %v", text, result.IsError)
	}

	for _, value := range []any{false, nil} {
		result, err := sessions[0].CallTool(t.Context(), &mcp.CallToolParams{
			Name: "request_change", Arguments: map[string]any{"name": "room.enabled", "value": value},
		})
		if err != nil {
			t.Fatal(err)
		}
		if result.IsError {
			t.Fatalf("request_change: %s", mcpResultText(t, result))
		}
		select {
		case request := <-changes:
			if change, exists := request["room.enabled"]; !exists || change.Value != value {
				t.Errorf("change request = %v, want room.enabled = %v", request, value)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("successful MCP result did not reach the registry")
		}
	}
}

func TestMCPHTTPRegistryErrors(t *testing.T) {
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "registry unavailable", http.StatusServiceUnavailable)
	}))
	defer registry.Close()
	session := connectMCPHTTP(t, startMCPHTTPTestServer(t, registry.URL, false))

	for _, tool := range []struct {
		name string
		args map[string]any
	}{
		{name: "get_register", args: map[string]any{"name": "room.temperature"}},
		{name: "list_registers"},
		{name: "request_change", args: map[string]any{"name": "room.temperature", "value": 22}},
	} {
		t.Run(tool.name, func(t *testing.T) {
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
				Name: tool.name, Arguments: tool.args,
			})
			if err != nil {
				t.Fatal(err)
			}
			if text := mcpResultText(t, result); !result.IsError || !strings.Contains(text, "503") {
				t.Errorf("result = %q, isError = %v, want registry error", text, result.IsError)
			}
		})
	}
}

func TestMCPHTTPCrossOrigin(t *testing.T) {
	endpoint := startMCPHTTPTestServer(t, "http://registry.invalid", true)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint+"/mcp",
		bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Origin", "https://untrusted.example")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Errorf("cross-origin POST status = %d, want 403", response.StatusCode)
	}
}

func TestMCPHTTPListenError(t *testing.T) {
	t.Setenv("REGISTRY", "http://registry.invalid")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	command := newMCPCmd()
	command.SetArgs([]string{"--http", listener.Addr().String()})
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	err = command.Execute()
	var listenErr *net.OpError
	if !errors.As(err, &listenErr) || listenErr.Op != "listen" {
		t.Errorf("occupied address error = %v, want listen failure", err)
	}
}

func TestMCPHTTPReadOnly(t *testing.T) {
	var writes atomic.Int64
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
			http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"registers": map[string]any{"room.temperature": map[string]any{"value": 21.5}},
		}); err != nil {
			t.Errorf("encode registry response: %v", err)
		}
	}))
	defer registry.Close()
	session := connectMCPHTTP(t, startMCPHTTPTestServer(t, registry.URL, true))
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"get_register", "list_registers"}) {
		t.Fatalf("read-only tools = %v", names)
	}
	for _, name := range names {
		var args map[string]any
		if name == "get_register" {
			args = map[string]any{"name": "room.temperature"}
		}
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: name, Arguments: args,
		})
		if err != nil {
			t.Fatal(err)
		}
		if text := mcpResultText(t, result); result.IsError || !strings.Contains(text, "21.5") {
			t.Errorf("read-only %s = %q, isError = %v", name, text, result.IsError)
		}
	}
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "request_change", Arguments: map[string]any{"name": "room.temperature", "value": 22},
	})
	if err == nil && (result == nil || !result.IsError) {
		t.Fatal("read-only server accepted request_change")
	}
	if count := writes.Load(); count != 0 {
		t.Errorf("read-only server sent %d writes to registry", count)
	}
}

func TestMCPInvalidMode(t *testing.T) {
	t.Setenv("REGISTRY", "")
	command := newMCPCmd()
	command.SetArgs([]string{"--mode", "invalid"})
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	err := command.Execute()
	if err == nil || !strings.Contains(err.Error(), "invalid MCP mode") {
		t.Errorf("invalid mode error = %v", err)
	}
}

func TestMCPStdioModes(t *testing.T) {
	if os.Getenv("REG_MCP_STDIO_TEST") == "1" {
		command := newMCPCmd()
		command.SetArgs(os.Args[slices.Index(os.Args, "--")+1:])
		if err := command.Execute(); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}

	t.Setenv("REGISTRY", "http://registry.invalid")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []struct {
		name string
		args []string
		rw   bool
	}{
		{name: "default RO"},
		{name: "explicit RO", args: []string{"--mode", "ro"}},
		{name: "explicit RW", args: []string{"--mode", "rw"}, rw: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			args := append([]string{"-test.run=^TestMCPStdioModes$", "--"}, mode.args...)
			command := exec.CommandContext(ctx, executable, args...)
			command.Env = append(os.Environ(), "REG_MCP_STDIO_TEST=1")
			command.Stderr = os.Stderr
			session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).
				Connect(ctx, &mcp.CommandTransport{Command: command}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := session.Close(); err != nil {
					t.Errorf("close stdio MCP client: %v", err)
				}
			}()
			tools, err := session.ListTools(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, tool := range tools.Tools {
				names = append(names, tool.Name)
			}
			slices.Sort(names)
			want := []string{"get_register", "list_registers"}
			if mode.rw {
				want = append(want, "request_change")
			}
			if !slices.Equal(names, want) {
				t.Errorf("stdio tools = %v, want %v", names, want)
			}
		})
	}
}
