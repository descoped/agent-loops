// Package plugin defines the versioned JSON wire contract and subprocess host
// adapters for out-of-process tools and verifiers.
package plugin

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	agentloops "github.com/descoped/agent-loops"
)

const (
	// ProtocolVersion is the current wire protocol version shared by plugin hosts.
	ProtocolVersion = 1

	// OpDescribeTool requests a plugin's ToolManifest.
	OpDescribeTool = "describe_tool"
	// OpExecuteTool invokes a tool plugin with JSON input.
	OpExecuteTool = "execute_tool"
	// OpDescribeVerifier requests a plugin's VerifierManifest.
	OpDescribeVerifier = "describe_verifier"
	// OpVerify invokes a verifier plugin against an Artifact and optional cited Facts.
	OpVerify = "verify"
)

// Request is the versioned envelope sent from host to plugin.
type Request struct {
	Version  int                  `json:"version"`
	Op       string               `json:"op"`
	Input    json.RawMessage      `json:"input,omitempty"`
	Artifact *agentloops.Artifact `json:"artifact,omitempty"`
	Facts    []agentloops.Fact    `json:"facts,omitempty"`
}

// ToolManifest describes a plugin tool's name, description, and JSON Schema.
// Access flags are intentionally omitted: access is always assigned by the host,
// never self-declared by plugins.
type ToolManifest struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema"`
}

// VerifierManifest describes a plugin verifier's identity.
type VerifierManifest struct {
	Name string `json:"name"`
}

// Response is the versioned envelope returned from plugin to host.
type Response struct {
	Version  int                    `json:"version"`
	OK       bool                   `json:"ok"`
	Tool     *ToolManifest          `json:"tool,omitempty"`
	Verifier *VerifierManifest      `json:"verifier,omitempty"`
	Output   *agentloops.ToolOutput `json:"output,omitempty"`
	Verdict  *agentloops.Verdict    `json:"verdict,omitempty"`
	Error    string                 `json:"error,omitempty"`
}

type wireToolOutput struct {
	Content string `json:"content"`
	IsError bool   `json:"is_error,omitempty"`
}

type wireResponse struct {
	Version  int                 `json:"version"`
	OK       bool                `json:"ok"`
	Tool     *ToolManifest       `json:"tool,omitempty"`
	Verifier *VerifierManifest   `json:"verifier,omitempty"`
	Output   *wireToolOutput     `json:"output,omitempty"`
	Verdict  *agentloops.Verdict `json:"verdict,omitempty"`
	Error    string              `json:"error,omitempty"`
}

func (w wireResponse) toResponse() Response {
	r := Response{
		Version:  w.Version,
		OK:       w.OK,
		Tool:     w.Tool,
		Verifier: w.Verifier,
		Verdict:  w.Verdict,
		Error:    w.Error,
	}
	if w.Output != nil {
		r.Output = &agentloops.ToolOutput{
			Content: w.Output.Content,
			IsError: w.Output.IsError,
		}
	}
	return r
}

// MarshalJSON encodes Response using canonical snake_case wire field names.
func (r Response) MarshalJSON() ([]byte, error) {
	w := wireResponse{
		Version:  r.Version,
		OK:       r.OK,
		Tool:     r.Tool,
		Verifier: r.Verifier,
		Verdict:  r.Verdict,
		Error:    r.Error,
	}
	if r.Output != nil {
		w.Output = &wireToolOutput{
			Content: r.Output.Content,
			IsError: r.Output.IsError,
		}
	}
	return json.Marshal(w)
}

// UnmarshalJSON strictly decodes a Response JSON object, rejecting unknown fields.
func (r *Response) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return errors.New("plugin response must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var w wireResponse
	if err := dec.Decode(&w); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return fmt.Errorf("trailing data: %w", cmp.Or(err, errors.New("unexpected trailing data")))
	}
	*r = w.toResponse()
	return nil
}

// DecodeResponse strictly decodes a versioned plugin Response, rejecting empty
// input, null, unknown fields, trailing data, and protocol version mismatches.
func DecodeResponse(raw []byte) (Response, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return Response{}, errors.New("empty plugin response")
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return Response{}, errors.New("plugin response must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var w wireResponse
	if err := dec.Decode(&w); err != nil {
		return Response{}, fmt.Errorf("decode plugin response: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Response{}, fmt.Errorf("decode plugin response trailing data: %w", cmp.Or(err, errors.New("unexpected trailing data")))
	}
	if w.Version != ProtocolVersion {
		return Response{}, fmt.Errorf("unsupported plugin protocol version %d (want %d)", w.Version, ProtocolVersion)
	}
	return w.toResponse(), nil
}
