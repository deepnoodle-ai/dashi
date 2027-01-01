// Package grok configures xAI's Responses endpoint. The provider tool options
// are adapted from Dive's web search, X search, collections search, and code
// execution tools (65c393f), Apache-2.0.
//
// # Provider tools
//
// Provider tool constructors return a definition-only tool.Tool: xAI runs it
// inside the model call, so it has no Executor and no hook sees its calls.
// Add it to a Runner with tool.List, or pass its Definition in llm.Input.Tools. A
// constructor returns an error only when its options can be invalid. These
// tools are bound to the destination named "grok" that New configures.
package grok

import (
	"context"
	"errors"
	"net/http"
	"os"

	"github.com/deepnoodle-ai/dashi/internal/providerhttp"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/openai/responses"
)

// DefaultEndpoint is xAI's Responses URL.
const DefaultEndpoint = "https://api.x.ai/v1/responses"

// USEndpoint is xAI's U.S. Responses URL. Set it as Config.Endpoint to have
// xAI run the model in the United States; any API key works there. It serves
// only some models, at a surcharge that the catalog's prices for this endpoint
// include, and answers 404 for the others. Provider tools may still run
// elsewhere.
const USEndpoint = "https://us.api.grok.com/v1/responses"

// Config supplies destination credentials and application-owned model
// evidence.
type Config struct {
	APIKey string
	// Endpoint defaults to DefaultEndpoint. Use USEndpoint to keep model
	// processing in the United States.
	Endpoint string
	Client   *http.Client
	// Timeouts bounds this client's HTTP model calls.
	Timeouts llm.HTTPTimeouts
	// Retries controls how a failed model call is sent again within one
	// Send. The zero value uses the llm.HTTPRetries defaults.
	Retries          llm.HTTPRetries
	Models           map[string]llm.ModelInfo
	CapabilityPolicy llm.CapabilityPolicy
}

// Client uses the Responses wire format with Grok's destination identity.
type Client struct {
	*responses.Client
	noKey error
}

var _ llm.Client = (*Client)(nil)

// Prepare rejects OpenAI-specific native formatting on the xAI route.
func (c *Client) Prepare(ctx context.Context, input llm.Input) (llm.Request, error) {
	if err := ctx.Err(); err != nil {
		return llm.Request{}, err
	}
	if len(input.OutputSchema) > 0 {
		if err := input.Validate(); err != nil {
			return llm.Request{}, &llm.Error{
				Provider: "grok",
				Category: llm.ErrorInvalidRequest,
				Cause:    err,
			}
		}
		return llm.Request{}, &llm.Error{
			Provider: "grok",
			Category: llm.ErrorUnsupported,
			Cause:    errors.New("grok: native output_schema is not qualified for this route"),
		}
	}
	return c.Client.Prepare(ctx, input)
}

// New selects xAI's endpoint without changing native model IDs.
func New(config Config) (*Client, error) {
	if config.Endpoint == "" {
		config.Endpoint = DefaultEndpoint
	}
	if config.APIKey == "" {
		config.APIKey = os.Getenv("XAI_API_KEY")
	}
	if config.APIKey == "" {
		config.APIKey = os.Getenv("GROK_API_KEY")
	}
	client, err := responses.New(responses.Config{
		Provider:         "grok",
		APIKey:           config.APIKey,
		Endpoint:         config.Endpoint,
		Client:           config.Client,
		Timeouts:         config.Timeouts,
		Retries:          config.Retries,
		Models:           config.Models,
		CapabilityPolicy: config.CapabilityPolicy,
	})
	if err != nil {
		return nil, err
	}
	return &Client{
		Client: client,
		noKey: providerhttp.NoAPIKey(
			client.Provider(),
			config.APIKey,
			(config.Endpoint == DefaultEndpoint || config.Endpoint == USEndpoint) &&
				config.Client == nil,
			"XAI_API_KEY or GROK_API_KEY",
		),
	}, nil
}

// Send fails before dispatch, with an error wrapping llm.ErrNoAPIKey, when
// New found no API key for one of xAI's endpoints.
func (c *Client) Send(ctx context.Context, call llm.Call) (llm.Result, error) {
	if c.noKey != nil {
		return providerhttp.NotSentResult(call.Request), c.noKey
	}
	return c.Client.Send(ctx, call)
}
