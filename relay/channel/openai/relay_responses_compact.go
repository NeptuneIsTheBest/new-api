package openai

import (
	"errors"
	"io"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

func OaiResponsesCompactionHandler(c *gin.Context, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}

	// Output is forwarded from responseBody. Keep the DTO's name and metadata
	// types so field validation still reports the same diagnostics.
	type OpenAIResponsesCompactionResponse struct {
		ID        string       `json:"id"`
		Object    string       `json:"object"`
		CreatedAt dto.IntValue `json:"created_at"`
		Usage     *dto.Usage   `json:"usage"`
		Error     any          `json:"error"`
	}
	var compactResp OpenAIResponsesCompactionResponse
	var decodeTarget any = &compactResp
	bodyType := common.GetJsonType(responseBody)
	if bodyType != "object" {
		// A top-level type mismatch names the public DTO, including its package.
		decodeTarget = &dto.OpenAIResponsesCompactionResponse{}
	}
	if err := common.Unmarshal(responseBody, decodeTarget); err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	if bodyType == "null" {
		return nil, types.NewOpenAIError(errors.New("expected compaction response object, got null"), types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	if oaiError := dto.GetOpenAIError(compactResp.Error); oaiError != nil && oaiError.Type != "" {
		return nil, types.WithOpenAIError(*oaiError, resp.StatusCode)
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)

	usage := dto.Usage{}
	if compactResp.Usage != nil {
		usage.PromptTokens = compactResp.Usage.InputTokens
		usage.CompletionTokens = compactResp.Usage.OutputTokens
		usage.TotalTokens = compactResp.Usage.TotalTokens
		if compactResp.Usage.InputTokensDetails != nil {
			usage.PromptTokensDetails.CachedTokens = compactResp.Usage.InputTokensDetails.CachedTokens
			usage.PromptTokensDetails.CacheWriteTokens = compactResp.Usage.InputTokensDetails.CacheWriteTokens
			usage.PromptTokensDetails.CacheWriteTokensDetails = compactResp.Usage.InputTokensDetails.CacheWriteTokensDetails
		}
	}

	return &usage, nil
}
