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
	llmclient "github.com/descoped/llm-client/go"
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

type wireMediaBlock struct {
	Type      string  `json:"type"`
	MediaType string  `json:"media_type,omitempty"`
	Data      string  `json:"data,omitempty"`
	URL       string  `json:"url,omitempty"`
	Filename  *string `json:"filename,omitempty"`
}

type wireToolOutput struct {
	Content string           `json:"content"`
	IsError bool             `json:"is_error,omitempty"`
	Media   []wireMediaBlock `json:"media,omitempty"`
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

func (w wireResponse) toResponse() (Response, error) {
	r := Response{
		Version:  w.Version,
		OK:       w.OK,
		Tool:     w.Tool,
		Verifier: w.Verifier,
		Verdict:  w.Verdict,
		Error:    w.Error,
	}
	if w.Output != nil {
		var media []llmclient.MediaBlock
		if len(w.Output.Media) > 0 {
			media = make([]llmclient.MediaBlock, 0, len(w.Output.Media))
			for i, wm := range w.Output.Media {
				var src llmclient.MediaSource
				switch {
				case wm.Data != "" && wm.URL != "":
					return Response{}, fmt.Errorf("plugin output media[%d] must not set both data and url", i)
				case wm.Data != "":
					if wm.MediaType == "" {
						return Response{}, fmt.Errorf("plugin output media[%d] base64 source requires media_type", i)
					}
					src = llmclient.Base64Source{MediaType: wm.MediaType, Data: wm.Data}
				case wm.URL != "":
					src = llmclient.URLSource{URL: wm.URL}
				default:
					return Response{}, fmt.Errorf("plugin output media[%d] requires data or url", i)
				}
				switch wm.Type {
				case "image":
					media = append(media, llmclient.ImageBlock{Source: src})
				case "document":
					var fn *string
					if wm.Filename != nil {
						v := *wm.Filename
						fn = &v
					}
					media = append(media, llmclient.DocumentBlock{Source: src, Filename: fn})
				default:
					return Response{}, fmt.Errorf("plugin output media[%d] unsupported type %q", i, wm.Type)
				}
			}
		}
		r.Output = &agentloops.ToolOutput{
			Content: w.Output.Content,
			IsError: w.Output.IsError,
			Media:   media,
		}
	}
	return r, nil
}

// CheckMediaAccess refuses media with a URL from a plugin tool without AccessEgress. The model provider requests the URL,
// so the plugin could otherwise send data to any server.
func CheckMediaAccess(out agentloops.ToolOutput, access agentloops.Access) error {
	if access&agentloops.AccessEgress != 0 {
		return nil
	}
	for i, mb := range out.Media {
		var src llmclient.MediaSource
		switch m := mb.(type) {
		case llmclient.ImageBlock:
			src = m.Source
		case llmclient.DocumentBlock:
			src = m.Source
		}
		if _, ok := src.(llmclient.Base64Source); !ok {
			return fmt.Errorf("plugin output media[%d] is not base64 data, which requires AccessEgress", i)
		}
	}
	return nil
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
		var wMedia []wireMediaBlock
		for i, mb := range r.Output.Media {
			var wm wireMediaBlock
			var src llmclient.MediaSource
			switch m := mb.(type) {
			case llmclient.ImageBlock:
				wm.Type, src = "image", m.Source
			case llmclient.DocumentBlock:
				wm.Type, src, wm.Filename = "document", m.Source, m.Filename
			default:
				return nil, fmt.Errorf("unsupported output media[%d] type %T", i, mb)
			}
			switch s := src.(type) {
			case llmclient.Base64Source:
				wm.MediaType, wm.Data = s.MediaType, s.Data
			case llmclient.URLSource:
				wm.URL = s.URL
			default:
				return nil, fmt.Errorf("unsupported output media[%d] source %T", i, src)
			}
			wMedia = append(wMedia, wm)
		}
		w.Output = &wireToolOutput{
			Content: r.Output.Content,
			IsError: r.Output.IsError,
			Media:   wMedia,
		}
	}
	return json.Marshal(w)
}

// UnmarshalJSON strictly decodes a versioned Response JSON object, rejecting
// empty input, null, unknown fields, trailing data, and protocol version mismatches.
func (r *Response) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return errors.New("empty plugin response")
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return errors.New("plugin response must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var w wireResponse
	if err := dec.Decode(&w); err != nil {
		return fmt.Errorf("decode plugin response: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return fmt.Errorf("decode plugin response trailing data: %w", cmp.Or(err, errors.New("unexpected trailing data")))
	}
	if w.Version != ProtocolVersion {
		return fmt.Errorf("unsupported plugin protocol version %d (want %d)", w.Version, ProtocolVersion)
	}
	resp, err := w.toResponse()
	if err != nil {
		return err
	}
	*r = resp
	return nil
}

// DecodeResponse strictly decodes a versioned plugin Response, rejecting empty
// input, null, unknown fields, trailing data, and protocol version mismatches.
func DecodeResponse(raw []byte) (Response, error) {
	var resp Response
	if err := resp.UnmarshalJSON(raw); err != nil {
		return Response{}, err
	}
	return resp, nil
}
