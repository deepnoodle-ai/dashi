package gemini

import (
	"encoding/json"
	"strings"

	"github.com/deepnoodle-ai/dashi/internal/outputschema"
	"github.com/deepnoodle-ai/dashi/internal/providerhttp"
	"github.com/deepnoodle-ai/dashi/llm"
)

// Both Gemini APIs accept llm.Input.OutputSchema natively: generateContent
// as generationConfig responseMimeType and responseJsonSchema, Interactions
// as response_format. Google constrains decoding to a subset of JSON Schema
// and ignores keywords outside it, such as minLength or pattern, so Dashi
// still validates the answer against the whole schema before it fills
// Result.Output
// (https://ai.google.dev/gemini-api/docs/generate-content/structured-output,
// read 2026-12-03).
//
// Tools may come with a schema: the schema shapes the final answer, and a
// response that calls a client tool has no final answer yet, so it carries
// no Output and no error. Google documents tools with a schema as a preview
// for Gemini 4 and Gemini 3.8 Flash. In live checks on 2026-12-03, Gemini 4
// answered after tool results; gemini-3.8-flash and gemini-3.1-flash-lite on
// Interactions called the tool again each time, and gemini-3.8-flash on
// generateContent did so when the tool result text was JSON.

// jsonMIMEType is the response MIME type that turns on the schema.
const jsonMIMEType = "application/json"

// validateOutput fills result.Output from a finished answer's text, or fails
// with ErrorProtocol when that text does not satisfy the schema. Thoughts and
// Google-run tool activity may sit beside the answer. The answer is the text
// after the last Google-run tool step, joined in order, as Google splits one
// answer across parts and steps; text before a tool step is a remark.
func validateOutput(
	provider string,
	result *llm.Result,
	rawSchema json.RawMessage,
) error {
	if result.Stop.Kind != llm.StopFinished {
		return nil
	}
	var text strings.Builder
	for _, part := range result.Message.Content {
		switch part.Kind {
		case llm.ContentToolCall:
			return nil
		case llm.ContentProviderToolUse, llm.ContentProviderToolResult:
			text.Reset()
		}
		if part.Kind == llm.ContentBlock && part.Block != nil && part.Block.Text != nil {
			text.WriteString(part.Block.Text.Text)
		}
	}
	raw := json.RawMessage(strings.TrimSpace(text.String()))
	if len(raw) == 0 {
		return providerhttp.Failure(provider, llm.ErrorProtocol, "output_schema: final response contains no text object")
	}
	schema, err := outputschema.Compile(rawSchema)
	if err == nil {
		err = outputschema.Validate(schema, raw)
	}
	if err != nil {
		return providerhttp.Failure(provider, llm.ErrorProtocol, "output_schema: %w", err)
	}
	result.Output = raw
	return nil
}
