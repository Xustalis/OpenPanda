// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"fmt"

	"github.com/Xustalis/OpenPanda/internal/mcp"
)

// ConfigureMCPCommand validates the replacement before running persist and
// publishes it only after persistence succeeds. Until then the current
// registry and server remain live.
func (e *Engine) ConfigureMCPCommand(ctx context.Context, cmd string, persist func() error) error {
	e.regMu.Lock()
	defer e.regMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	reg := buildToolRegistry(e, e.hermes, e.projects, e.remind)
	var client *mcp.Client
	if cmd != "" {
		parts := splitCommand(cmd)
		if len(parts) == 0 {
			return fmt.Errorf("askengine: empty MCP command")
		}
		var err error
		client, err = mcp.NewStdioClient(ctx, parts[0], nil, parts[1:]...)
		if err != nil {
			return fmt.Errorf("askengine: start MCP server: %w", err)
		}
		if err := registerMCPTools(ctx, reg, client); err != nil {
			client.Close()
			return fmt.Errorf("askengine: register MCP tools: %w", err)
		}
	}

	if persist != nil {
		if err := persist(); err != nil {
			if client != nil {
				_ = client.Close()
			}
			return err
		}
	}

	old := e.mcp
	e.registry = reg
	e.mcp = client
	e.mcpCommand = cmd
	if old != nil {
		old.Close()
	}
	return nil
}
