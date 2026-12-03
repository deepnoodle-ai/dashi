package gemini

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"regexp"

	"github.com/deepnoodle-ai/dashi/tool"
)

// GoogleSearchToolOptions binds Google Search grounding to a destination.
type GoogleSearchToolOptions struct {
	// Provider names the configured destination; empty means "google",
	// which a Vertex client with the default provider name also accepts.
	Provider string
}

// NewGoogleSearchTool enables Google's managed grounding search.
func NewGoogleSearchTool(options GoogleSearchToolOptions) tool.Tool {
	return newProviderTool(options.Provider, "google_search", "googleSearch", nil)
}

// URLContextToolOptions binds URL context retrieval to a destination.
type URLContextToolOptions struct {
	// Provider names the configured destination; empty means "google",
	// which a Vertex client with the default provider name also accepts.
	Provider string
}

// NewURLContextTool enables retrieval of URLs supplied in the prompt.
func NewURLContextTool(options URLContextToolOptions) tool.Tool {
	return newProviderTool(options.Provider, "url_context", "urlContext", nil)
}

// CodeExecutionToolOptions binds Gemini code execution to a destination.
type CodeExecutionToolOptions struct {
	// Provider names the configured destination; empty means "google",
	// which a Vertex client with the default provider name also accepts.
	Provider string
}

// NewCodeExecutionTool enables Gemini's provider-managed code execution.
func NewCodeExecutionTool(options CodeExecutionToolOptions) tool.Tool {
	return newProviderTool(options.Provider, "code_execution", "codeExecution", nil)
}

// FileSearchToolOptions selects indexed stores and optional retrieval
// controls.
type FileSearchToolOptions struct {
	// Provider names the configured destination; empty means "google". File
	// search stores belong to one destination, so this binding is exact.
	Provider string `json:"-"`
	// StoreNames selects the indexed corpora this call can search; at least
	// one is required.
	StoreNames []string `json:"fileSearchStoreNames"`
	// TopK limits returned chunks; zero uses the API default.
	TopK int `json:"topK,omitempty"`
	// MetadataFilter applies a provider-side document filter.
	MetadataFilter string `json:"metadataFilter,omitempty"`
}

// NewFileSearchTool declares Google's managed search over indexed files.
func NewFileSearchTool(options FileSearchToolOptions) (tool.Tool, error) {
	if len(options.StoreNames) == 0 || options.TopK < 0 {
		return tool.Tool{}, errors.New(
			"gemini: file search requires stores and nonnegative top K",
		)
	}
	raw, err := json.Marshal(options)
	if err != nil {
		return tool.Tool{}, err
	}
	return newProviderTool(options.Provider, "file_search", "fileSearch", raw), nil
}

// MCPToolOptions names one remote MCP server for NewMCPTool.
type MCPToolOptions struct {
	// Provider names the configured destination; empty means "google".
	// Vertex AI refuses remote MCP, so a Vertex client refuses this tool.
	Provider string `json:"-"`
	// Name labels the server in tool steps. Google requires lowercase
	// snake_case, such as "weather_service".
	Name string `json:"name"`
	// URL is the server's public HTTPS endpoint, without credentials, query,
	// or fragment. The server must speak Streamable HTTP.
	URL string `json:"url"`
	// AllowedTools restricts the server's tools the model may call; empty
	// allows all of them.
	AllowedTools []string `json:"allowed_tools,omitempty"`
}

// NewMCPTool lets the model call the tools of a remote MCP server; Google
// connects to the server and runs each call. It works only on
// NewInteractions on the Gemini API and sends no authentication. With
// tool.Definition.DeferLoading set, the server's tools wait behind
// Google's tool search until the model loads them; where tool search is
// unavailable (Vertex AI, or a model without it) the server goes in full
// with a warning. No Dashi hook sees the calls before Google runs them: list only
// read-only tools in AllowedTools, or use Dashi's mcp package to approve
// each call.
func NewMCPTool(options MCPToolOptions) (tool.Tool, error) {
	if err := validateMCPTool(options); err != nil {
		return tool.Tool{}, err
	}
	raw, err := json.Marshal(options)
	if err != nil {
		return tool.Tool{}, err
	}
	t := newProviderTool(options.Provider, "mcp:"+options.Name, mcpServerType, raw)
	t.Definition.ProviderTool.API = InteractionsAPI
	return t, nil
}

// mcpServerType is the Interactions wire name of the remote MCP tool.
const mcpServerType = "mcp_server"

// mcpServerName is Google's rule for server names: a 400 answers any other.
var mcpServerName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

func validateMCPTool(options MCPToolOptions) error {
	if !mcpServerName.MatchString(options.Name) {
		return errors.New("gemini: mcp server name must be lowercase snake_case, such as weather_service")
	}
	u, err := url.Parse(options.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" ||
		u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return errors.New("gemini: mcp server requires an HTTPS URL without credentials or query")
	}
	for _, name := range options.AllowedTools {
		if name == "" {
			return errors.New("gemini: mcp allowed tool names cannot be empty")
		}
	}
	return nil
}

func newProviderTool(
	provider string,
	name string,
	toolType string,
	options json.RawMessage,
) tool.Tool {
	if provider == "" {
		provider = "google"
	}
	definition := tool.Definition{
		Name: name,
		Kind: tool.KindProviderTool,
		ProviderTool: &tool.ProviderToolSpec{
			Provider: provider,
			API:      API,
			Type:     toolType,
			Options:  options,
		},
	}
	if toolType == "googleSearch" || toolType == "urlContext" ||
		toolType == "fileSearch" {
		definition.Annotations.ReadOnly = new(true)
	}
	return tool.Tool{Definition: definition}
}

// boundTo reports whether spec may be sent to the destination named
// provider. Binding is exact, except that an option-free tool bound to the
// default "google" destination also serves "google-vertex": it carries no
// destination-specific data, such as file search stores.
func boundTo(spec *tool.ProviderToolSpec, provider string) bool {
	if spec.Provider == provider {
		return true
	}
	if spec.Provider != "google" || provider != "google-vertex" ||
		len(spec.Options) > 0 {
		return false
	}
	switch spec.Type {
	case "googleSearch", "urlContext", "codeExecution":
		return true
	}
	return false
}

func (wire codec) providerTool(
	definition tool.Definition,
) (map[string]any, error) {
	spec := definition.ProviderTool
	if spec.API == InteractionsAPI {
		return nil, wire.unsupported(
			"provider tool %q needs gemini.NewInteractions",
			definition.Name,
		)
	}
	if !boundTo(spec, wire.origin.Provider) || spec.API != API {
		return nil, wire.unsupported(
			"provider tool %q requires its own destination",
			definition.Name,
		)
	}
	config := map[string]any{}
	switch spec.Type {
	case "googleSearch":
		if definition.Name != "google_search" || len(spec.Options) > 0 {
			return nil, wire.unsupported("google search requires no options")
		}
		config["googleSearch"] = map[string]any{}
	case "urlContext":
		if definition.Name != "url_context" || len(spec.Options) > 0 {
			return nil, wire.unsupported("url context requires no options")
		}
		config["urlContext"] = map[string]any{}
	case "codeExecution":
		if definition.Name != "code_execution" || len(spec.Options) > 0 {
			return nil, wire.unsupported("code execution requires no options")
		}
		config["codeExecution"] = map[string]any{}
	case "fileSearch":
		if definition.Name != "file_search" {
			return nil, wire.unsupported("file search requires name file_search")
		}
		var options FileSearchToolOptions
		if err := decodeFileSearchOptions(spec.Options, &options); err != nil ||
			len(options.StoreNames) == 0 || options.TopK < 0 {
			return nil, wire.unsupported("file search requires valid stores and top K")
		}
		config["fileSearch"] = options
	default:
		return nil, wire.unsupported("provider tool type %q", spec.Type)
	}
	return config, nil
}

func decodeFileSearchOptions(
	raw json.RawMessage,
	out *FileSearchToolOptions,
) error {
	return decodeStrict(raw, out)
}

// decodeStrict decodes exactly one options object with no unknown fields.
func decodeStrict(raw json.RawMessage, out any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("gemini: provider tool options require one object")
	}
	return nil
}

// providerTool encodes a Google-run tool for the Interactions API. The
// constructors above record API; Interactions accepts those tools too, and
// a tool that only Interactions knows records InteractionsAPI.
func (wire interactionsCodec) providerTool(
	definition tool.Definition,
) (map[string]any, error) {
	spec := definition.ProviderTool
	if spec.Type == mcpServerType && wire.vertex {
		// Vertex answers mcp_server with a 400 (checked 2026-12-03).
		return nil, wire.unsupported("remote MCP tool %q runs on the Gemini API only, not Vertex AI", definition.Name)
	}
	if !boundTo(spec, wire.origin.Provider) ||
		(spec.API != API && spec.API != InteractionsAPI) {
		return nil, wire.unsupported(
			"provider tool %q requires its own destination",
			definition.Name,
		)
	}
	switch spec.Type {
	case "googleSearch":
		if definition.Name != "google_search" || len(spec.Options) > 0 {
			return nil, wire.unsupported("google search requires no options")
		}
		return map[string]any{"type": "google_search"}, nil
	case "urlContext":
		if definition.Name != "url_context" || len(spec.Options) > 0 {
			return nil, wire.unsupported("url context requires no options")
		}
		return map[string]any{"type": "url_context"}, nil
	case "codeExecution":
		if definition.Name != "code_execution" || len(spec.Options) > 0 {
			return nil, wire.unsupported("code execution requires no options")
		}
		return map[string]any{"type": "code_execution"}, nil
	case "fileSearch":
		if definition.Name != "file_search" {
			return nil, wire.unsupported("file search requires name file_search")
		}
		var options FileSearchToolOptions
		if err := decodeFileSearchOptions(spec.Options, &options); err != nil ||
			len(options.StoreNames) == 0 || options.TopK < 0 {
			return nil, wire.unsupported("file search requires valid stores and top K")
		}
		config := map[string]any{
			"type":                    "file_search",
			"file_search_store_names": options.StoreNames,
		}
		if options.TopK > 0 {
			config["top_k"] = options.TopK
		}
		if options.MetadataFilter != "" {
			config["metadata_filter"] = options.MetadataFilter
		}
		return config, nil
	case mcpServerType:
		var options MCPToolOptions
		if err := decodeStrict(spec.Options, &options); err != nil ||
			validateMCPTool(options) != nil || definition.Name != "mcp:"+options.Name {
			return nil, wire.unsupported("mcp server tool requires options from gemini.NewMCPTool")
		}
		config := map[string]any{
			"type": mcpServerType,
			"name": options.Name,
			"url":  options.URL,
		}
		if len(options.AllowedTools) > 0 {
			config["allowed_tools"] = []any{map[string]any{
				"mode":  "auto",
				"tools": options.AllowedTools,
			}}
		}
		return config, nil
	}
	return nil, wire.unsupported("provider tool type %q", spec.Type)
}
