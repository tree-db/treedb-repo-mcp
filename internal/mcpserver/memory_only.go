package mcpserver

import (
	"github.com/snissn/treedb-repo-mcp/internal/memory"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

// NewMemoryOnly creates a standalone, zero-repository MCP server exposing only
// the 8 pure Agentic Memory tools (memory_retain, memory_recall, memory_invalidate,
// memory_link, memory_graph, memory_handoff, memory_pack, memory_consolidate).
func NewMemoryOnly(st *store.Store, svc *memory.Service) *Server {
	if svc == nil && st != nil {
		svc = memory.NewService(st)
	}
	return &Server{
		store:      st,
		mem:        svc,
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
		"memory_consolidate":
		return true
	default:
		return false
	}
}
