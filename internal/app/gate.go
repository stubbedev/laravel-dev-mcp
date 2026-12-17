package app

import (
	"encoding/json"
	"fmt"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/laraveld/version"
)

type toolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"` //nolint:tagliatelle // MCP wire-format name, as tools.json spells it
}

// toolRegistry is the parsed tool set: the definitions exposed to clients, the
// resolved input schema per tool name, and the handler per tool name.
// Validation is internal, so it covers every tool regardless of whether the
// tool is currently exposed to the client.
type toolRegistry struct {
	tools      []toolDef
	validators map[string]*jsonschema.Resolved
	handlers   map[string]toolHandler
}

// loadTools parses the embedded tools.json once, building the input-schema
// validators for every tool (validators are internal, so populating them costs
// no client context).
//
//nolint:gochecknoglobals // the tool registry is process-wide, built once from the embedded tools.json
var loadTools = sync.OnceValues(func() (*toolRegistry, error) { return parseTools([]byte(toolsJSON)) })

func parseTools(data []byte) (*toolRegistry, error) {
	var defs []toolDef

	err := json.Unmarshal(data, &defs)
	if err != nil {
		return nil, fmt.Errorf("parse tool definitions: %w", err)
	}

	reg := &toolRegistry{
		tools:      defs,
		validators: make(map[string]*jsonschema.Resolved, len(defs)),
		handlers:   toolHandlers(),
	}

	for _, def := range defs {
		resolved, err := resolveInputSchema(def.InputSchema)
		if err != nil {
			return nil, fmt.Errorf("tool %s: %w", def.Name, err)
		}

		reg.validators[def.Name] = resolved
	}

	return reg, nil
}

func resolveInputSchema(raw json.RawMessage) (*jsonschema.Resolved, error) {
	var schema jsonschema.Schema

	err := json.Unmarshal(raw, &schema)
	if err != nil {
		return nil, fmt.Errorf("parse input schema: %w", err)
	}

	resolved, err := schema.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("resolve input schema: %w", err)
	}

	return resolved, nil
}

// newServer builds one session's mcp.Server with the full Laravel tool set
// exposed up front.
func (s toolServer) newServer() *mcp.Server {
	// The SDK defaults are what we want for everything but the instructions.
	opts := new(mcp.ServerOptions)
	opts.Instructions = serverInstructions

	srv := mcp.NewServer(
		&mcp.Implementation{
			Name:        version.Name,
			Title:       "",
			Description: "",
			Version:     version.Version,
			WebsiteURL:  "",
			Icons:       nil,
		},
		opts,
	)
	for _, def := range s.tools.tools {
		srv.AddTool(toolFromDef(def), s.dispatchCall)
	}

	return srv
}

func toolFromDef(def toolDef) *mcp.Tool {
	return &mcp.Tool{
		Meta:         nil,
		Annotations:  nil,
		Description:  def.Description,
		InputSchema:  def.InputSchema,
		Name:         def.Name,
		OutputSchema: nil,
		Title:        "",
		Icons:        nil,
	}
}
