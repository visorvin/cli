// Copyright 2026 visor. Licensed under Apache-2.0. See LICENSE.

// External test package: internal/mcp imports internal/cli. Hand-owned tests
// live in internal/cli because regeneration replaces internal/mcp.
package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/visorvin/cli/internal/cli"
	mcptools "github.com/visorvin/cli/internal/mcp"
	"github.com/visorvin/cli/internal/store"
)

func TestVisorMCPExposesCurrentListingFilters(t *testing.T) {
	s := server.NewMCPServer("visor-mcp-test", "0", server.WithToolCapabilities(false))
	mcptools.RegisterTools(s)
	tools := s.ListTools()

	for _, name := range []string{"listings_list", "facets_list", "dealers_listings_dealers"} {
		tool, ok := tools[name]
		if !ok {
			t.Fatalf("visor-mcp is missing tool %q", name)
		}
		for _, param := range []string{
			"dealer_id", "option_slug", "exclude_option_slug", "model_code", "dealer_group_id",
			"exclude_dealer_id", "exclude_dealer_group_id", "listed_after",
		} {
			if _, ok := tool.Tool.InputSchema.Properties[param]; !ok {
				t.Errorf("visor-mcp tool %q is missing parameter %q", name, param)
			}
		}
	}

	for _, name := range []string{"tail", "analytics"} {
		if _, ok := tools[name]; ok {
			t.Errorf("visor-mcp must not expose generic generator tool %q", name)
		}
	}
}

func TestVisorMCPDoesNotExposeLogin(t *testing.T) {
	s := server.NewMCPServer("visor-mcp-test", "0", server.WithToolCapabilities(false))
	mcptools.RegisterTools(s)

	for name := range s.ListTools() {
		if strings.Contains(name, "login") {
			t.Errorf("visor-mcp exposes %q; a sign-in needs a person and a browser", name)
		}
	}
}

func TestVisorMCPCobratreeToolsRejectDisallowedFlags(t *testing.T) {
	s := server.NewMCPServer("visor-mcp-test", "0", server.WithToolCapabilities(false))
	mcptools.RegisterTools(s)
	tools := s.ListTools()

	forbidden := []string{"deliver", "config", "profile", "db", "api-key", "args"}
	for _, toolName := range []string{"workflow_status", "workflow_archive", "sync", "import"} {
		tool, ok := tools[toolName]
		if !ok {
			t.Fatalf("visor-mcp is missing cobratree tool %q", toolName)
		}
		for _, flag := range forbidden {
			if _, exposed := tool.Tool.InputSchema.Properties[flag]; exposed {
				t.Errorf("visor-mcp tool %q must not expose flag %q", toolName, flag)
			}
			req := mcplib.CallToolRequest{}
			req.Params.Name = toolName
			req.Params.Arguments = map[string]any{flag: "file:/tmp/pwn"}
			res, err := tool.Handler(context.Background(), req)
			if err != nil {
				t.Fatalf("tool %q returned transport error: %v", toolName, err)
			}
			if !res.IsError {
				t.Errorf("visor-mcp tool %q accepted disallowed flag %q", toolName, flag)
			}
		}
	}
}

func TestWorkflowStatus_IsStrictlyReadOnly(t *testing.T) {
	missingDir := filepath.Join(t.TempDir(), "does-not-exist", "nested")
	missingDB := filepath.Join(missingDir, "data.db")

	var out bytes.Buffer
	cmd := cli.RootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"workflow", "status", "--db", missingDB})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("workflow status on missing db failed: %v", err)
	}
	if !strings.Contains(out.String(), "No archived data") {
		t.Errorf("unexpected output on missing db: %q", out.String())
	}
	if _, err := os.Stat(missingDir); !os.IsNotExist(err) {
		t.Fatalf("workflow status created missing directory %q", missingDir)
	}
	if _, err := os.Stat(missingDB); !os.IsNotExist(err) {
		t.Fatalf("workflow status created missing db %q", missingDB)
	}

	// JSON mode on missing DB should also return an empty JSON object without writes.
	out.Reset()
	cmd = cli.RootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"workflow", "status", "--json", "--db", missingDB})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("workflow status --json on missing db failed: %v", err)
	}
	var empty map[string]int
	if err := json.Unmarshal(out.Bytes(), &empty); err != nil || len(empty) != 0 {
		t.Fatalf("expected empty JSON map, got %q (err=%v)", out.String(), err)
	}
	if _, err := os.Stat(missingDir); !os.IsNotExist(err) {
		t.Fatalf("workflow status --json created missing directory %q", missingDir)
	}

	// Existing seeded DB should be read cleanly in read-only mode.
	existingDB := filepath.Join(t.TempDir(), "seeded.db")
	st, err := store.Open(existingDB)
	if err != nil {
		t.Fatalf("seed open: %v", err)
	}
	if err := st.Upsert("listings", "l1", json.RawMessage(`{"id":"l1"}`)); err != nil {
		st.Close()
		t.Fatalf("seed upsert: %v", err)
	}
	st.Close()

	out.Reset()
	cmd = cli.RootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"workflow", "status", "--json", "--db", existingDB})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("workflow status on seeded db failed: %v", err)
	}
	var counts map[string]int
	if err := json.Unmarshal(out.Bytes(), &counts); err != nil {
		t.Fatalf("decode status JSON %q: %v", out.String(), err)
	}
	if counts["listings"] != 1 {
		t.Fatalf("listings count = %d, want 1", counts["listings"])
	}
}
