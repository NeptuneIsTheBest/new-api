package dto

import (
	"encoding/json"
	"net/http"

	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/samber/lo"
)

type OpenAIResponsesCompactionRequest struct {
	Model                string           `json:"model"`
	Input                json.RawMessage  `json:"input,omitempty"`
	Image                json.RawMessage  `json:"image,omitempty"`
	Instructions         json.RawMessage  `json:"instructions,omitempty"`
	PreviousResponseID   string           `json:"previous_response_id,omitempty"`
	Tools                json.RawMessage  `json:"tools,omitempty"`
	Reasoning            *Reasoning       `json:"reasoning,omitempty"`
	SafetyIdentifier     *json.RawMessage `json:"safety_identifier,omitempty"`
	ServiceTier          string           `json:"service_tier,omitempty"`
	PromptCacheKey       json.RawMessage  `json:"prompt_cache_key,omitempty"`
	PromptCacheOptions   json.RawMessage  `json:"prompt_cache_options,omitempty"`
	PromptCacheRetention json.RawMessage  `json:"prompt_cache_retention,omitempty"`
	// Codex compact request parity:
	// https://github.com/openai/codex/commit/53d59722268dde82fb93c1f37964ce196c2a86d7
	// https://github.com/openai/codex/commit/5d6f23a27bf9c90709af527a7108c1c2eadf5123
	ParallelToolCalls json.RawMessage `json:"parallel_tool_calls,omitempty"`
	Text              json.RawMessage `json:"text,omitempty"`
}

// ToResponsesRequest adapts a compact request for the shared Responses pipeline.
// Keep parallel_tool_calls for Codex compatibility, but leave out text.
func (r *OpenAIResponsesCompactionRequest) ToResponsesRequest() *OpenAIResponsesRequest {
	return &OpenAIResponsesRequest{
		Model:                r.Model,
		Input:                r.Input,
		Image:                r.Image,
		Instructions:         r.Instructions,
		PreviousResponseID:   r.PreviousResponseID,
		Tools:                r.Tools,
		ParallelToolCalls:    r.ParallelToolCalls,
		Reasoning:            r.Reasoning,
		SafetyIdentifier:     lo.FromPtr(r.SafetyIdentifier),
		ServiceTier:          r.ServiceTier,
		PromptCacheKey:       r.PromptCacheKey,
		PromptCacheOptions:   r.PromptCacheOptions,
		PromptCacheRetention: r.PromptCacheRetention,
	}
}

// GetTokenCountMeta may borrow strings from Input, just like the Responses estimate.
func (r *OpenAIResponsesCompactionRequest) GetTokenCountMeta() *types.TokenCountMeta {
	return r.ToResponsesRequest().GetTokenCountMeta()
}

func (r *OpenAIResponsesCompactionRequest) IsStream(c *http.Request) bool {
	return false
}

func (r *OpenAIResponsesCompactionRequest) SetModelName(modelName string) {
	if modelName != "" {
		r.Model = modelName
	}
}
