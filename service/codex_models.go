package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
)

const (
	codexLatestReleaseURL      = "https://api.github.com/repos/openai/codex/releases/latest"
	codexClientVersionCacheTTL = time.Hour
	// The unfiltered upstream catalog can include long per-model instructions.
	maxCodexUpstreamBytes = 8 << 20
)

type codexClientVersionCache struct {
	sync.Mutex
	version   string
	expiresAt time.Time
}

var latestCodexClientVersion codexClientVersionCache

func GetLatestCodexClientVersion(ctx context.Context, client *http.Client) (string, error) {
	return latestCodexClientVersion.get(ctx, client, codexLatestReleaseURL, time.Now())
}

func (cache *codexClientVersionCache) get(ctx context.Context, client *http.Client, releaseURL string, now time.Time) (string, error) {
	cache.Lock()
	defer cache.Unlock()

	if cache.version != "" && now.Before(cache.expiresAt) {
		return cache.version, nil
	}

	version, err := fetchLatestCodexClientVersion(ctx, client, releaseURL)
	if err != nil {
		if cache.version != "" {
			cache.expiresAt = now.Add(codexClientVersionCacheTTL)
			return cache.version, nil
		}
		return "", err
	}

	cache.version = version
	cache.expiresAt = now.Add(codexClientVersionCacheTTL)
	return version, nil
}

func fetchLatestCodexClientVersion(ctx context.Context, client *http.Client, releaseURL string) (string, error) {
	if client == nil {
		return "", fmt.Errorf("nil http client")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releaseURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "new-api")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("codex release lookup failed: status=%d", resp.StatusCode)
	}

	var release struct {
		Name       string `json:"name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := common.DecodeJson(resp.Body, &release); err != nil {
		return "", err
	}
	if release.Draft || release.Prerelease {
		return "", fmt.Errorf("latest codex release is not stable")
	}
	version := strings.TrimSpace(release.Name)
	if version == "" {
		return "", fmt.Errorf("latest codex release has no version name")
	}
	return version, nil
}

func FetchCodexModels(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	oauthKey *CodexOAuthKey,
	clientVersion string,
) (statusCode int, models []string, err error) {
	statusCode, catalog, err := fetchCodexCatalog(ctx, client, baseURL, oauthKey, clientVersion)
	return statusCode, catalog.slugs(), err
}

// Keep the upstream model objects intact, including optional fields introduced
// by newer clients. Management APIs only need the ordered list of slugs.
type codexModel map[string]any
type codexCatalog []codexModel

// Required by ModelInfo in addition to a base instruction or message template.
var codexModelFields = [...]string{
	"slug", "display_name", "supported_reasoning_levels", "shell_type", "visibility",
	"supported_in_api", "priority", "support_verbosity", "truncation_policy", "experimental_supported_tools",
}

func (catalog codexCatalog) slugs() []string {
	if catalog == nil {
		return nil
	}
	names := make([]string, 0, len(catalog))
	for _, item := range catalog {
		names = append(names, item["slug"].(string))
	}
	return names
}

// Codex decodes the entire array as ModelInfo. A slug alone is usable for
// channel management but would invalidate every other model in the picker.
func (catalog codexCatalog) publicModels() map[string]codexModel {
	models := make(map[string]codexModel, len(catalog))
nextModel:
	for _, item := range catalog {
		messages, _ := item["model_messages"].(map[string]any)
		_, hasBase := item["base_instructions"].(string)
		_, hasTemplate := messages["instructions_template"].(string)
		if !hasBase && !hasTemplate {
			continue
		}
		for _, field := range codexModelFields {
			if item[field] == nil {
				continue nextModel
			}
		}
		stripCodexAccountFields(map[string]any(item))
		models[item["slug"].(string)] = item
	}
	return models
}

// An upstream proxy may decorate individual models with account metadata.
// Remove those fields before caching, including inside extension objects.
func stripCodexAccountFields(value any) {
	switch v := value.(type) {
	case map[string]any:
		for name, child := range v {
			switch strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(name, "_", ""), "-", "")) {
			case "key", "apikey", "xapikey", "channelkey", "authorization", "token", "accesstoken", "refreshtoken", "idtoken",
				"account", "accountid", "accountinfo", "chatgptaccountid", "email", "user", "userid", "chatgptuserid",
				"organizationid", "credential", "credentials", "password", "secret":
				delete(v, name)
			default:
				stripCodexAccountFields(child)
			}
		}
	case []any:
		for _, child := range v {
			stripCodexAccountFields(child)
		}
	}
}

func fetchCodexCatalog(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	oauthKey *CodexOAuthKey,
	clientVersion string,
) (int, codexCatalog, error) {
	if client == nil {
		return 0, nil, fmt.Errorf("nil http client")
	}
	if oauthKey == nil {
		return 0, nil, fmt.Errorf("nil oauth key")
	}

	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	accessToken := strings.TrimSpace(oauthKey.AccessToken)
	accountID := strings.TrimSpace(oauthKey.AccountID)
	clientVersion = strings.TrimSpace(clientVersion)
	if baseURL == "" {
		return 0, nil, fmt.Errorf("empty baseURL")
	}
	if accessToken == "" {
		return 0, nil, fmt.Errorf("codex channel: access_token is required")
	}
	if accountID == "" {
		return 0, nil, fmt.Errorf("codex channel: account_id is required")
	}
	if clientVersion == "" {
		return 0, nil, fmt.Errorf("codex channel: client_version is required")
	}

	modelsURL, err := url.Parse(baseURL + "/backend-api/codex/models")
	if err != nil {
		return 0, nil, err
	}
	query := modelsURL.Query()
	query.Set("client_version", clientVersion)
	modelsURL.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL.String(), nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("ChatGPT-Account-Id", accountID)
	req.Header.Set("User-Agent", "codex-cli/"+clientVersion)
	req.Header.Set("Accept", "application/json")

	// A redirect must never carry the channel's bearer or account headers.
	noRedirects := *client
	noRedirects.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := noRedirects.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return resp.StatusCode, nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCodexUpstreamBytes+1))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if len(body) > maxCodexUpstreamBytes {
		return resp.StatusCode, nil, fmt.Errorf("codex model catalog exceeds size limit")
	}

	var result struct {
		Models codexCatalog `json:"models"`
	}
	if err := common.Unmarshal(body, &result); err != nil {
		return resp.StatusCode, nil, err
	}
	if result.Models == nil {
		return resp.StatusCode, nil, fmt.Errorf("missing codex model catalog")
	}

	seen := make(map[string]struct{}, len(result.Models))
	models := make(codexCatalog, 0, len(result.Models))
	for _, item := range result.Models {
		slug, _ := item["slug"].(string)
		slug = strings.TrimSpace(slug)
		if slug == "" {
			continue
		}
		if _, ok := seen[slug]; ok {
			continue
		}
		seen[slug] = struct{}{}
		item["slug"] = slug
		models = append(models, item)
	}
	return resp.StatusCode, models, nil
}
