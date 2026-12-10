package core

import (
	"github.com/acentricai/acentric-runtime/internal/executors"
	"github.com/acentricai/acentric-runtime/internal/mcp"
	"github.com/acentricai/acentric-runtime/internal/search"
)

// MCP, search, and code-mode runner contracts re-exported during modular extraction.
type (
	MCPServerInfo = mcp.ServerInfo
	MCPTool       = mcp.Tool
	MCPClient     = mcp.Client

	SearchResult = search.Result
	SearchClient = search.Client

	CodeTool    = executors.CodeTool
	CodeGlobal  = executors.CodeGlobal
	CodeStart   = executors.CodeStart
	CodeCall    = executors.CodeCall
	CodeOutcome = executors.CodeOutcome
	CodeOutput  = executors.CodeOutput
	CodeEnd     = executors.CodeEnd
	CodeRun     = executors.CodeRun
	CodeRunner  = executors.CodeRunner
)

const (
	CodeErrScript  = executors.CodeErrScript
	CodeErrSandbox = executors.CodeErrSandbox
	CodeErrTimeout = executors.CodeErrTimeout
	CodeErrAborted = executors.CodeErrAborted
)
