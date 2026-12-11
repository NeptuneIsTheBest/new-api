package jsplugin

import (
	"errors"
	"io"
	"slices"
	"sync"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
	"golang.org/x/text/encoding"
	"golang.org/x/text/transform"
)

// routeJSONStorage keeps the plugin's original text with the storage it came
// from. A rewritten request gets its own cache.
type routeJSONStorage struct {
	common.BodyStorage
	once sync.Once
	raw  []byte
	err  error
}

func (s *routeJSONStorage) originalText() ([]byte, error) {
	s.once.Do(func() { s.raw, s.err = s.BodyStorage.Bytes() })
	return s.raw, s.err
}

// DecodeRouteJSONBody builds the Go view of one JSON request. When a decoder
// needs the original text up front, Go can borrow strings from the same bytes.
func DecodeRouteJSONBody(c *gin.Context, request *RouteRequestContext) error {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return err
	}
	source, ok := storage.(*routeJSONStorage)
	if !ok {
		source = &routeJSONStorage{BodyStorage: storage}
		c.Set(common.KeyBodyStorage, source)
	}
	var value any
	var text []byte
	ordered := routeNeedsJSONTextUpfront(c)
	if storage.IsDisk() && !ordered {
		if err := decodeDiskRouteJSON(storage, &value); err != nil {
			return err
		}
	} else {
		raw, err := source.originalText()
		if err != nil {
			return err
		}
		if !utf8.Valid(raw) {
			return errors.New("JSON body must be valid UTF-8")
		}
		if err := common.UnmarshalNoCopy(raw, &value); err != nil {
			return err
		}
		if ordered {
			text = raw
		}
	}
	request.Body = map[string]any{"kind": string(BodyJSON), "value": value}
	request.BodyText = text
	return nil
}

func routeNeedsJSONTextUpfront(c *gin.Context) bool {
	if route, ok := common.GetContextKeyType[PinnedRoute](c, ContextKeyPinnedRoute); ok {
		candidates := route.Candidates
		if len(candidates) == 0 {
			candidates = []RouteBinding{{Plugin: route.Plugin, Route: route.Route}}
		}
		// Queries take no body. A model-scoped decoder may be skipped after
		// reading the Go value, even if it is the only candidate.
		unscoped := false
		for _, candidate := range candidates {
			if candidate.Route.Type == RouteTypeQuery {
				continue
			}
			if candidate.Plugin == nil || !candidate.Plugin.Meta.PreservesJSONOrder() {
				return false
			}
			unscoped = unscoped || len(candidate.Route.Models) == 0
		}
		return unscoped
	}
	endpoint, ok := common.GetContextKeyType[PinnedEndpoint](c, ContextKeyPinnedEndpoint)
	if !ok || endpoint.Plugin == nil {
		return false
	}
	// Initial preparation calls every candidate. After a rewrite, only the
	// selected channel's decoder runs on each attempt.
	if len(endpoint.Candidates) > 0 && !c.GetBool(ContextKeyRequestRefreshed) {
		return slices.ContainsFunc(endpoint.Candidates, func(candidate ProtocolBinding) bool {
			return candidate.Plugin != nil && candidate.Plugin.Meta.PreservesJSONOrder()
		})
	}
	return endpoint.Plugin.Meta.PreservesJSONOrder() &&
		!slices.ContainsFunc(endpoint.Candidates, func(candidate ProtocolBinding) bool {
			return candidate.Plugin == nil || !candidate.Plugin.Meta.PreservesJSONOrder()
		})
}

// The JSON decoder accepts invalid UTF-8 inside strings. Check the wire bytes
// first, leaving the seekable file reader available for bounded-window decode.
func decodeDiskRouteJSON(storage common.BodyStorage, value any) error {
	reader, err := storage.NewReader()
	if err != nil {
		return err
	}
	defer reader.Close()
	if _, err := io.Copy(io.Discard, transform.NewReader(reader, encoding.UTF8Validator)); err != nil {
		if errors.Is(err, encoding.ErrInvalidUTF8) {
			return errors.New("JSON body must be valid UTF-8")
		}
		return err
	}
	if at, ok := reader.(io.ReaderAt); ok {
		return common.DecodeJsonBody(io.NewSectionReader(at, 0, storage.Size()), value)
	}
	replay, err := storage.NewReader()
	if err != nil {
		return err
	}
	defer replay.Close()
	return common.DecodeJsonBody(replay, value)
}

// LoadRouteBodyText supplies the original JSON for an ordered decoder or an
// image parameter override. Programmatically constructed requests can supply
// BodyText themselves or provide just the Go value.
func LoadRouteBodyText(c *gin.Context, request *RouteRequestContext, needed bool) error {
	if !needed || request.BodyText != nil {
		return nil
	}
	body, _ := request.Body.(map[string]any)
	if body["kind"] != string(BodyJSON) {
		return nil
	}
	source, ok := common.GetContextKeyType[*routeJSONStorage](c, common.KeyBodyStorage)
	if !ok {
		return nil
	}
	raw, err := source.originalText()
	if err != nil {
		return err
	}
	request.BodyText = raw
	return nil
}
