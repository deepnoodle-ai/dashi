package llm

import "errors"

// ReasoningPolicy selects how preparation handles reasoning that cannot be
// replayed to the selected destination.
type ReasoningPolicy string

const (
	// ReasoningReject preserves the strict default.
	ReasoningReject ReasoningPolicy = ""
	// ReasoningOmit permits dropping only recognized, unreplayable reasoning.
	ReasoningOmit ReasoningPolicy = "omit"
)

// ProviderToolActivityPolicy controls omission of completed foreign provider
// tool work.
type ProviderToolActivityPolicy string

const (
	// ProviderToolReject preserves the strict default for provider-owned work.
	ProviderToolReject ProviderToolActivityPolicy = ""
	// ProviderToolOmit permits recorded omission of complete, paired foreign
	// work: a use with its result, or an approval request with its response.
	// It also permits dropping a provider tool search pair from the same
	// destination when the request does not offer the search tool or a tool
	// the search loaded, which the provider would reject.
	ProviderToolOmit ProviderToolActivityPolicy = "omit"
)

// CitationPolicy selects how preparation handles text citations that cannot
// be replayed to the selected destination.
type CitationPolicy string

const (
	// CitationReject preserves the strict default.
	CitationReject CitationPolicy = ""
	// CitationOmit permits sending a text block without its citations when
	// they cannot be replayed to the selected destination: a citation from
	// another provider, API, model, or scope, or one from the destination
	// that lacks its raw provider data. The text itself is kept.
	CitationOmit CitationPolicy = "omit"
)

// ContentPolicy selects specific content losses for one input. It never
// authorizes dropping unknown opaque content or private data on other kinds.
type ContentPolicy struct {
	// UnreplayableReasoning permits omission only when reasoning cannot be
	// represented at the selected destination.
	UnreplayableReasoning ReasoningPolicy `json:"unreplayable_reasoning,omitempty"`

	// ForeignProviderToolActivity permits omission of complete provider-owned work
	// only when its private replay cannot reach the selected destination.
	ForeignProviderToolActivity ProviderToolActivityPolicy `json:"foreign_provider_tool_activity,omitempty"`

	// UnreplayableCitations permits dropping the citations of text when they
	// cannot be replayed to the selected destination, including citations
	// from the destination that lack raw provider data. The text itself is
	// kept.
	UnreplayableCitations CitationPolicy `json:"unreplayable_citations,omitempty"`
}

// Validate rejects unknown loss policies rather than silently ignoring them.
func (p ContentPolicy) Validate() error {
	switch p.UnreplayableReasoning {
	case ReasoningReject, ReasoningOmit:
	default:
		return errors.New("llm: unsupported unreplayable reasoning policy")
	}
	switch p.ForeignProviderToolActivity {
	case ProviderToolReject, ProviderToolOmit:
	default:
		return errors.New("llm: unsupported foreign provider tool activity policy")
	}
	switch p.UnreplayableCitations {
	case CitationReject, CitationOmit:
		return nil
	default:
		return errors.New("llm: unsupported unreplayable citations policy")
	}
}
