package toolsearch

// resultTypes are the provider block and item types that carry the result
// of a provider's own tool search. Dashi recognizes search activity by
// these types, never by tool name.
var resultTypes = map[string]bool{
	"tool_search_tool_result": true, // Anthropic Messages
	"tool_search_output":      true, // OpenAI Responses
	"tool_search_result":      true, // Gemini Interactions
}

// useTypes are the provider item types of a tool search call that name the
// search themselves. Anthropic's call is a generic server_tool_use; it is a
// search call when its result is a search result.
var useTypes = map[string]bool{
	"tool_search_call": true, // OpenAI Responses, Gemini Interactions
}

// ResultType reports whether t is the type of a provider tool search result.
func ResultType(t string) bool { return resultTypes[t] }

// UseType reports whether t is the type of a provider tool search call that
// can be recognized without its result.
func UseType(t string) bool { return useTypes[t] }
