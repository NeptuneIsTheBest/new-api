package service

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/samber/hot"
	"golang.org/x/sync/singleflight"
)

const (
	codexCatalogTimeout   = 4 * time.Second
	codexCatalogFreshness = 10 * time.Minute
	codexCatalogMaxAge    = time.Hour
)

type codexCatalogEntry struct {
	fetchedAt time.Time
	models    map[string]codexModel
}

var (
	codexCatalogCache   = hot.NewHotCache[string, codexCatalogEntry](hot.LRU, 64).WithTTL(codexCatalogMaxAge).Build()
	codexCatalogFetches singleflight.Group
	codexCatalogSlots   = make(chan struct{}, 8)
)

type codexModelSource struct {
	channelID int
	baseURL   string
	client    *http.Client
	key       *CodexOAuthKey
}

func newCodexModelSource(channel *model.Channel) (*codexModelSource, error) {
	if channel == nil || channel.Type != constant.ChannelTypeCodex {
		return nil, fmt.Errorf("channel type is not Codex")
	}
	if channel.ChannelInfo.IsMultiKey {
		return nil, fmt.Errorf("codex channel does not support multi-key model discovery")
	}
	key, err := parseCodexOAuthKey(channel.Key)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(key.AccessToken) == "" || strings.TrimSpace(key.AccountID) == "" {
		return nil, fmt.Errorf("codex channel: missing account or access token")
	}
	setting := channel.GetSetting()
	client, err := GetHttpClientWithProxySettings(setting.Proxy, setting)
	if err != nil {
		return nil, err
	}
	baseURL := channel.GetBaseURL()
	if baseURL == "" {
		baseURL = constant.GetChannelBaseURL(constant.ChannelTypeCodex)
	}
	return &codexModelSource{channel.Id, baseURL, client, key}, nil
}

func FetchCodexChannelModels(channel *model.Channel) ([]string, error) {
	source, err := newCodexModelSource(channel)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// The GitHub release lookup is not an upstream request; it always verifies
	// certificates, whatever the channel's TLS setting says.
	releaseClient, err := GetHttpClientWithProxy(channel.GetSetting().Proxy)
	if err != nil {
		return nil, err
	}
	clientVersion, err := GetLatestCodexClientVersion(ctx, releaseClient)
	if err != nil {
		return nil, fmt.Errorf("failed to get Codex client version: %w", err)
	}
	_, catalog, err := source.fetch(ctx, clientVersion)
	return catalog.slugs(), err
}

func (s *codexModelSource) fetch(ctx context.Context, clientVersion string) (int, codexCatalog, error) {
	status, catalog, err := fetchCodexCatalog(ctx, s.client, s.baseURL, s.key, clientVersion)
	if err != nil {
		return status, nil, err
	}
	if status == http.StatusUnauthorized {
		if s.channelID <= 0 {
			return status, nil, fmt.Errorf("codex channel credential expired; save the channel before retrying model fetch")
		}
		key, channel, refreshErr := RefreshCodexChannelCredential(ctx, s.channelID, CodexCredentialRefreshOptions{ResetCaches: true})
		if refreshErr != nil {
			return status, nil, fmt.Errorf("failed to refresh Codex channel credential: %w", refreshErr)
		}
		// Never retry with another account's credential after a channel edit.
		currentURL := channel.GetBaseURL()
		if currentURL == "" {
			currentURL = constant.GetChannelBaseURL(constant.ChannelTypeCodex)
		}
		if key.AccountID != s.key.AccountID || currentURL != s.baseURL {
			return status, nil, fmt.Errorf("codex channel changed during model discovery")
		}
		status, catalog, err = fetchCodexCatalog(ctx, s.client, s.baseURL, key, clientVersion)
		if err != nil {
			return status, nil, err
		}
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return status, nil, fmt.Errorf("upstream status: %d", status)
	}
	return status, catalog, nil
}

// Only the channel's upstream metadata is cached. The caller applies the
// current abilities, aliases and token limits on every request.
func (s *codexModelSource) models(ctx context.Context, version string) (map[string]codexModel, error) {
	key := fmt.Sprintf("%d\x00%s\x00%s\x00%s", s.channelID, s.baseURL, strings.TrimSpace(s.key.AccountID), version)
	cached, found, _ := codexCatalogCache.Get(key)
	if found && time.Since(cached.fetchedAt) < codexCatalogFreshness {
		return cached.models, nil
	}
	if ctx.Err() != nil {
		if found && time.Since(cached.fetchedAt) < codexCatalogMaxAge {
			return cached.models, nil
		}
		return nil, ctx.Err()
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(codexCatalogTimeout)
	}
	result := codexCatalogFetches.DoChan(key, func() (any, error) {
		if entry, ok, _ := codexCatalogCache.Get(key); ok && time.Since(entry.fetchedAt) < codexCatalogFreshness {
			return entry.models, nil
		}
		// Each waiter can leave independently. Disconnecting the first caller
		// must not cancel the upstream request for the others.
		fetchCtx, cancel := context.WithDeadline(context.Background(), deadline)
		defer cancel()
		select {
		case codexCatalogSlots <- struct{}{}:
			defer func() { <-codexCatalogSlots }()
		case <-fetchCtx.Done():
			return nil, fetchCtx.Err()
		}
		status, catalog, err := s.fetch(fetchCtx, version)
		if err != nil {
			if status >= 400 && status < 500 && status != http.StatusTooManyRequests && status != http.StatusRequestTimeout {
				codexCatalogCache.Delete(key)
			}
			return nil, err
		}
		models := catalog.publicModels()
		if len(catalog) != 0 && len(models) == 0 {
			return nil, fmt.Errorf("invalid codex model metadata")
		}
		codexCatalogCache.Set(key, codexCatalogEntry{fetchedAt: time.Now(), models: models})
		return models, nil
	})

	var err error
	select {
	case response := <-result:
		if response.Err == nil {
			return response.Val.(map[string]codexModel), nil
		}
		err = response.Err
	case <-ctx.Done():
		err = ctx.Err()
	}
	if entry, ok, _ := codexCatalogCache.Get(key); ok && time.Since(entry.fetchedAt) < codexCatalogMaxAge {
		return entry.models, nil
	}
	return nil, err
}
