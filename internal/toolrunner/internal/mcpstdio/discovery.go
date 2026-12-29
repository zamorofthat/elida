//go:build darwin || linux

package mcpstdio

import (
	"bufio"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"

	"elida/internal/mcpcatalog"
)

const maxFrame = 64 << 10

type discovery struct {
	ResultType   string   `json:"resultType"`
	Versions     []string `json:"supportedVersions"`
	Capabilities struct {
		Tools *struct{} `json:"tools"`
	} `json:"capabilities"`
	Meta struct {
		Server struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"io.modelcontextprotocol/serverInfo"`
	} `json:"_meta"`
}

func (d discovery) valid() bool {
	return d.ResultType == "complete" && len(d.Versions) == 1 && d.Versions[0] == mcpcatalog.ProtocolVersion &&
		d.Capabilities.Tools != nil && d.Meta.Server.Name == mcpcatalog.ServerID && d.Meta.Server.Version == mcpcatalog.ServerVersion
}

type listing struct {
	ResultType string `json:"resultType"`
	Tools      []struct {
		Name        string         `json:"name"`
		Description jsontext.Value `json:"description"`
		Input       jsontext.Value `json:"inputSchema"`
		Output      jsontext.Value `json:"outputSchema"`
	} `json:"tools"`
}

func (l listing) valid() bool {
	if l.ResultType != "complete" || len(l.Tools) != 1 {
		return false
	}
	tool := l.Tools[0]
	// Descriptions are untrusted. Only the name and exact schemas are bound.
	return tool.Name == mcpcatalog.Tool && (tool.Description == nil || tool.Description.Kind() == '"') &&
		tool.Input.Canonicalize() == nil && string(tool.Input) == mcpcatalog.InputSchema &&
		tool.Output.Canonicalize() == nil && string(tool.Output) == mcpcatalog.OutputSchema
}

type discoveryResult interface{ valid() bool }

func readReply(r *bufio.Reader, id string, result discoveryResult) error {
	frame, err := r.ReadSlice('\n')
	if err != nil || len(frame) > maxFrame+1 || r.Buffered() != 0 {
		return errDiscovery
	}
	return validateReply(frame, id, result)
}

func validateReply(frame []byte, id string, result discoveryResult) error {
	var reply struct {
		JSONRPC string         `json:"jsonrpc"`
		ID      string         `json:"id"`
		Result  jsontext.Value `json:"result"`
	}
	strict := json.RejectUnknownMembers(true)
	if json.Unmarshal(frame, &reply, strict) != nil || reply.JSONRPC != "2.0" || reply.ID != id ||
		json.Unmarshal(reply.Result, result, strict) != nil || !result.valid() {
		return errDiscovery
	}
	return nil
}

func clientMeta() map[string]any {
	return map[string]any{
		"io.modelcontextprotocol/protocolVersion":    mcpcatalog.ProtocolVersion,
		"io.modelcontextprotocol/clientInfo":         map[string]string{"name": "elida-catalog", "version": "1.0.0"},
		"io.modelcontextprotocol/clientCapabilities": struct{}{},
	}
}

func discover(in io.Writer, out *bufio.Reader) error {
	enc := jsontext.NewEncoder(in)
	return checkCatalog(func(method string, result discoveryResult) error {
		id := rand.Text()
		req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": map[string]any{"_meta": clientMeta()}}
		if json.MarshalEncode(enc, req) != nil {
			return errDiscovery
		}
		return readReply(out, id, result)
	})
}

func checkCatalog(check func(string, discoveryResult) error) error {
	if err := check("server/discover", &discovery{}); err != nil {
		return err
	}
	return check("tools/list", &listing{})
}
