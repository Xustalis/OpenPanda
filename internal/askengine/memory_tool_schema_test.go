// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"testing"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// Every tool that can change the curated tier declares the explicit-request
// assertion. A schema without it is a tool the model can only call wrongly:
// the executor refuses the write, and the model has no way to learn why.
func TestMemoryWriteToolsDeclareUserRequested(t *testing.T) {
	cfg := config.Default()
	cfg.Storage.MemoryPath = t.TempDir()
	e := &Engine{cfg: cfg, db: testdb.Open(t)}
	reg := buildToolRegistry(e, memory.NewHermes(cfg.Storage.MemoryPath), nil, nil)

	for _, name := range []string{memory.ToolAdd, memory.ToolReplace, memory.ToolRemove} {
		tool, ok := reg.Lookup(name)
		if !ok {
			t.Fatalf("%s is not registered", name)
		}
		props, _ := tool.Schema["properties"].(map[string]any)
		arg, ok := props["user_requested"].(map[string]any)
		if !ok || arg["type"] != "boolean" {
			t.Fatalf("%s does not declare a boolean user_requested: %v", name, tool.Schema)
		}
	}

	addTool, ok := reg.Lookup(memory.ToolAdd)
	if !ok {
		t.Fatalf("%s is not registered", memory.ToolAdd)
	}
	addProps, _ := addTool.Schema["properties"].(map[string]any)
	for _, field := range []string{"visibility", "lifecycle", "recheck_at", "bundle_id"} {
		if _, exists := addProps[field]; !exists {
			t.Fatalf("memory_add schema missing living-partner field %q", field)
		}
	}
}
