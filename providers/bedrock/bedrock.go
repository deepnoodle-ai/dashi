// Package bedrock configures Amazon Bedrock's OpenAI-compatible Responses
// endpoint. It lives in its own Go module, so applications that do not use
// Bedrock do not depend on the AWS SDK:
//
//	go get github.com/deepnoodle-ai/dashi/providers/bedrock
//
// # Authentication
//
// A Bedrock API key, from Config.APIKey or AWS_BEARER_TOKEN_BEDROCK, is sent
// as a bearer token. Without one, requests are signed with AWS Signature
// Version 4 for the service "bedrock", using Config.Credentials or the AWS
// SDK's default credential chain (environment, shared files, SSO, and
// instance roles). The identity needs bedrock:InvokeModel on the inference
// profile and on the account's default project. Credentials are retrieved
// at the first Send, not in New.
//
// # Models and Regions
//
// Model IDs are inference profiles, such as "global.amazon.ergo-1.0" or
// "us.amazon.ergo-1.0". The catalog documents the endpoints of the four US
// Regions that serve both profiles; in any other Region, supply ModelInfo in
// Config.Models to get catalog limits and prices (see catalog.Entry.Bind).
package bedrock

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/deepnoodle-ai/dashi/internal/providerhttp"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/openai/responses"
)

// DefaultRegion is the Region used when neither Config.Region nor the AWS
// SDK's configuration (AWS_REGION, AWS_DEFAULT_REGION, or the profile) names
// one.
const DefaultRegion = "us-east-1"

// DefaultEndpoint is the Responses URL in DefaultRegion.
const DefaultEndpoint = "https://bedrock-runtime." + DefaultRegion +
	".amazonaws.com/openai/v1/responses"

// Endpoint returns the Responses URL of Bedrock's OpenAI-compatible
// endpoint in region, such as "us-west-2".
func Endpoint(region string) string {
	return "https://bedrock-runtime." + region +
		".amazonaws.com/openai/v1/responses"
}

// Config supplies destination credentials and application-owned model
// evidence.
type Config struct {
	// APIKey is a Bedrock API key, sent as a bearer token. It defaults to
	// AWS_BEARER_TOKEN_BEDROCK. With neither, requests are signed with SigV4.
	APIKey string
	// Credentials signs requests when there is no API key. Nil uses the AWS
	// SDK's default credential chain.
	Credentials aws.CredentialsProvider
	// Region selects the regional endpoint when Endpoint is empty, and is the
	// SigV4 signing Region. It defaults to the Region a bedrock-runtime
	// Endpoint names, then the AWS SDK's Region, then DefaultRegion.
	Region string
	// Endpoint overrides the Responses URL built from Region.
	Endpoint string
	// Client supplies the transport. When requests are signed, the signer
	// wraps its transport.
	Client *http.Client
	// Timeouts bounds this client's HTTP model calls.
	Timeouts llm.HTTPTimeouts
	// Retries controls how a failed model call is sent again within one
	// Send. The zero value uses the llm.HTTPRetries defaults.
	Retries          llm.HTTPRetries
	Models           map[string]llm.ModelInfo
	CapabilityPolicy llm.CapabilityPolicy
}

// Client uses the Responses wire format with Bedrock's destination identity.
// Native output_schema needs model evidence that states structured output
// support; the catalog does not claim it for this route yet.
type Client struct {
	*responses.Client
	// bearer reports that requests carry an API key.
	bearer bool
	// credentials signs requests when bearer is false; nil when the AWS SDK
	// configuration failed to load and Config named none.
	credentials aws.CredentialsProvider
	// required reports that missing credentials fail Send: the endpoint is a
	// bedrock-runtime URL and no custom HTTP client can authenticate.
	required bool
	// loadErr is why the AWS SDK configuration failed to load, if it did.
	loadErr error
}

var _ llm.Client = (*Client)(nil)

// New resolves the Region and authentication mode without network calls.
func New(config Config) (*Client, error) {
	if config.APIKey == "" {
		config.APIKey = os.Getenv("AWS_BEARER_TOKEN_BEDROCK")
	}
	c := &Client{bearer: config.APIKey != ""}
	// LoadDefaultConfig reads only the environment and shared files; the
	// credential chain it returns is retrieved lazily.
	var sdk aws.Config
	if (config.Region == "" && endpointRegion(config.Endpoint) == "") ||
		(!c.bearer && config.Credentials == nil) {
		sdk, c.loadErr = awsconfig.LoadDefaultConfig(context.Background())
	}
	// A Bedrock endpoint names its Region, which is also the signing Region.
	region := config.Region
	if region == "" {
		region = endpointRegion(config.Endpoint)
	}
	if region == "" {
		region = sdk.Region
	}
	if region == "" {
		region = DefaultRegion
	}
	if config.Endpoint == "" {
		config.Endpoint = Endpoint(region)
	}
	c.required = endpointRegion(config.Endpoint) != "" && config.Client == nil
	httpClient := config.Client
	if !c.bearer {
		c.credentials = config.Credentials
		if c.credentials == nil {
			c.credentials = sdk.Credentials
		}
		if c.credentials != nil {
			if _, cached := c.credentials.(*aws.CredentialsCache); !cached {
				c.credentials = aws.NewCredentialsCache(c.credentials)
			}
			httpClient = signedClient(config.Client, c.credentials, region, !c.required)
		}
	}
	client, err := responses.New(responses.Config{
		Provider:         "bedrock",
		APIKey:           config.APIKey,
		Endpoint:         config.Endpoint,
		Client:           httpClient,
		Timeouts:         config.Timeouts,
		Retries:          config.Retries,
		Models:           config.Models,
		CapabilityPolicy: config.CapabilityPolicy,
	})
	if err != nil {
		return nil, err
	}
	c.Client = client
	return c, nil
}

// endpointRegion returns the Region in a bedrock-runtime URL, or "".
func endpointRegion(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	rest, ok := strings.CutPrefix(u.Hostname(), "bedrock-runtime.")
	if !ok {
		return ""
	}
	region, _, ok := strings.Cut(rest, ".")
	if !ok {
		return ""
	}
	return region
}

// signedClient copies base, or a zero client, with its transport wrapped by
// a SigV4 signer. The Responses client disables redirects itself.
func signedClient(base *http.Client, credentials aws.CredentialsProvider, region string, unsigned bool) *http.Client {
	var client http.Client
	if base != nil {
		client = *base
	}
	client.Transport = &signer{
		next:        client.Transport,
		credentials: credentials,
		region:      region,
		unsigned:    unsigned,
	}
	return &client
}

// Send fails before dispatch, with an error wrapping llm.ErrNoAPIKey, when
// there is no API key and no AWS credentials for a bedrock-runtime endpoint.
// With another endpoint, such as a proxy, or a custom HTTP client, either of
// which may authenticate requests itself, the request is sent unsigned.
func (c *Client) Send(ctx context.Context, call llm.Call) (llm.Result, error) {
	if err := c.checkCredentials(ctx); err != nil {
		return providerhttp.NotSentResult(call.Request), err
	}
	return c.Client.Send(ctx, call)
}

// checkCredentials retrieves SigV4 credentials before dispatch, so a missing
// identity is reported as not sent rather than as a transport failure.
func (c *Client) checkCredentials(ctx context.Context) error {
	if c.bearer {
		return nil
	}
	cause := c.loadErr
	if c.credentials != nil {
		_, cause = c.credentials.Retrieve(ctx)
		if cause == nil {
			return nil
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.required {
		return nil
	}
	err := fmt.Errorf(
		"%w: set AWS_BEARER_TOKEN_BEDROCK or AWS credentials, or Config.APIKey",
		llm.ErrNoAPIKey,
	)
	if cause != nil {
		err = fmt.Errorf("%w: %v", err, cause)
	}
	return &llm.Error{
		Provider:   c.Client.Provider(),
		Category:   llm.ErrorAuthentication,
		SendStatus: llm.SendStatusNotSent,
		Cause:      err,
	}
}
