package mcpserver

import (
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

// NewMemoryOnly creates a standalone, zero-repository MCP server exposing the
// 8 Agentic Memory tools plus the 4 agent coordination tools (register_turn,
// agent_activity, agent_message, agent_lease).
func NewMemoryOnly(st *store.Store, svc *memory.Service) *Server {
	return NewMemoryOnlyWithCoord(st, svc, nil)
}

// NewMemoryOnlyWithCoord creates a standalone memory + coordination MCP server
// backed by an explicit coord.Service.
func NewMemoryOnlyWithCoord(st *store.Store, svc *memory.Service, coordSvc *coord.Service) *Server {
	if svc == nil && st != nil {
		svc = memory.NewService(st)
	}
	var coordStore *store.Store
	if coordSvc != nil {
		coordStore = st
	}
	return &Server{
		store:      st,
		mem:        svc,
		coord:      coordSvc,
		coordStore: coordStore,
		memoryOnly: true,
	}
}

func isMemoryOnlyTool(name string) bool {
	switch name {
	case "memory_retain",
		"memory_recall",
		"memory_invalidate",
		"memory_link",
		"memory_graph",
		"memory_handoff",
		"memory_pack",
		"memory_consolidate",
		"register_turn",
		"agent_activity",
		"agent_message",
		"agent_lease":
		return true
	default:
		return false
	}
}
