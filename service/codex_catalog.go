package service

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/reasoning"
)

const maxCodexCatalogBytes = 1 << 20

// CodexModelCatalog resolves the client's local names against the catalogs of
// channels that can actually serve them. The filter runs on the request goroutine.
func CodexModelCatalog(ctx context.Context, version string, groups []string, visible func(string) bool) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, codexCatalogTimeout)
	defer cancel()
	routes, err := model.GetEnabledModelChannelIDs(ctx, groups, constant.ChannelTypeCodex)
	if err != nil {
		return nil, err
	}
	// Check visibility once per local name, regardless of how many channels
	// advertise it. Never load credentials for a denied route.
	ids := make(map[int]struct{})
	for name, choices := range routes {
		if strings.TrimSpace(name) == "" || !visible(name) {
			delete(routes, name)
			continue
		}
		for _, id := range choices {
			ids[id] = struct{}{}
		}
	}
	if len(ids) == 0 {
		return codexCatalog{}.encode()
	}
	channels, err := model.GetChannelsByIdsWithContext(ctx, slices.Collect(maps.Keys(ids)))
	if err != nil {
		return nil, err
	}
	type channelCatalog struct {
		channel *model.Channel
		mapping map[string]string
		waiting []string
		ready   bool
		err     error
		models  map[string]codexModel
	}
	sources := make(map[int]*channelCatalog, len(channels))
	for _, channel := range channels {
		if channel.Type != constant.ChannelTypeCodex || channel.Status != common.ChannelStatusEnabled || channel.ChannelInfo.IsMultiKey {
			continue
		}
		source := &channelCatalog{channel: channel}
		if raw := channel.GetModelMapping(); raw != "" && common.UnmarshalJsonStr(raw, &source.mapping) != nil {
			continue
		}
		sources[channel.Id] = source
	}

	type candidate struct {
		source *channelCatalog
		slug   string
	}
	pending := make(map[string][]candidate)
	for name, choices := range routes {
		for _, id := range choices {
			source := sources[id]
			if source == nil {
				continue
			}
			target, _, err := ResolveModelMapping(name, source.mapping)
			if err == nil {
				pending[name] = append(pending[name], candidate{source, reasoning.BaseModelName(target)})
			}
		}
	}

	// Each unresolved name waits only for its preferred source. A failed
	// channel can fall back immediately, without waiting for unrelated ones.
	selected := make(codexCatalog, 0, len(pending))
	names := slices.Collect(maps.Keys(pending))
	var queue []*channelCatalog
	done := make(chan *channelCatalog)
	active := 0
	var fetchErr error
	var succeeded bool
	for {
		for _, name := range names {
			for i, choice := range pending[name] {
				source := choice.source
				if !source.ready {
					if len(source.waiting) == 0 {
						queue = append(queue, source)
					}
					source.waiting = append(source.waiting, name)
					pending[name] = pending[name][i:]
					break
				}
				item := source.models[choice.slug]
				if item == nil {
					continue
				}
				local := maps.Clone(item)
				if local["slug"] != name {
					local["slug"], local["display_name"] = name, name
				}
				selected = append(selected, local)
				break
			}
		}

		for active < cap(codexCatalogSlots) && len(queue) > 0 {
			source := queue[0]
			queue = queue[1:]
			active++
			go func() {
				upstream, err := newCodexModelSource(source.channel)
				if err == nil {
					source.models, err = upstream.models(ctx, version)
				}
				source.err = err
				done <- source
			}()
		}
		if active == 0 {
			break
		}
		source := <-done
		active--
		source.ready = true
		names = source.waiting
		if source.err != nil {
			fetchErr = source.err
		} else {
			succeeded = true
		}
	}
	if !succeeded && fetchErr != nil {
		return nil, fetchErr
	}
	return selected.encode()
}

// Automatic gateway discovery in Codex rejects the whole response above 1 MiB.
// Encode one model at a time so many aliases cannot multiply the memory used by
// the instruction templates. Only drop whole models as a last resort.
func (catalog codexCatalog) encode() ([]byte, error) {
	slices.SortFunc(catalog, func(a, b codexModel) int {
		left, _ := a["priority"].(float64)
		right, _ := b["priority"].(float64)
		if order := cmp.Compare(left, right); order != 0 {
			return order
		}
		return strings.Compare(a["slug"].(string), b["slug"].(string))
	})
	names := make(map[string]bool, len(catalog))
	for _, item := range catalog {
		names[item["slug"].(string)] = true
	}
	for _, item := range catalog {
		if item["upgrade"] != nil {
			upgrade, _ := item["upgrade"].(map[string]any)
			target, _ := upgrade["model"].(string)
			if !names[target] {
				delete(item, "upgrade")
			}
		}
		if target, ok := item["auto_review_model_override"].(string); ok && !names[target] {
			delete(item, "auto_review_model_override")
		}
	}

	const (
		full = iota
		deduplicated
		compact
		essential
	)
	var response struct {
		Models []common.RawMessage `json:"models"`
	}
	for mode := full; mode <= essential; mode++ {
		response.Models = make([]common.RawMessage, 0, len(catalog))
		size := len(`{"models":[]}`)
		overflow := false
		for _, item := range catalog {
			messages, _ := item["model_messages"].(map[string]any)
			template, hasTemplate := messages["instructions_template"].(string)
			if mode >= compact && hasTemplate {
				item["base_instructions"] = template
			}
			switch mode {
			case deduplicated:
				// Codex restores a missing template from base_instructions.
				if hasTemplate && template == item["base_instructions"] {
					messages = maps.Clone(messages)
					delete(messages, "instructions_template")
					item["model_messages"] = messages
				}
			case compact:
				delete(item, "model_messages")
				delete(item, "description")
				delete(item, "availability_nux")
				delete(item, "upgrade")
				delete(item, "auto_review_model_override")
			case essential:
				// Large provider extensions must not displace selectable models.
				reduced := make(codexModel, len(codexModelFields)+5)
				for _, field := range codexModelFields {
					reduced[field] = item[field]
				}
				for _, field := range []string{"base_instructions", "context_window", "default_reasoning_level", "input_modalities", "tool_mode"} {
					if value, ok := item[field]; ok {
						reduced[field] = value
					}
				}
				item = reduced
			}
			encoded, err := common.Marshal(item)
			if err != nil {
				return nil, err
			}
			if size+len(encoded) > maxCodexCatalogBytes {
				overflow = true
				if mode == essential && len(response.Models) == 0 {
					continue
				}
				break
			}
			response.Models = append(response.Models, encoded)
			size += len(encoded) + 1 // comma before the next model
		}
		if !overflow {
			break
		}
	}
	if len(catalog) != 0 && len(response.Models) == 0 {
		return nil, errors.New("codex model exceeds catalog size limit")
	}
	return common.Marshal(response)
}
