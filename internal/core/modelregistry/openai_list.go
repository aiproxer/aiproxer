package modelregistry

import (
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// OpenAIModelList is the minimal OpenAI-compatible GET /v1/models response body.
type OpenAIModelList struct {
	Object string        `json:"object"`
	Data   []OpenAIModel `json:"data"`
}

// OpenAIModel is an advertised model ID and its backend kind.
type OpenAIModel struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
}

func openAIModelID(backendID, canonicalID string) string {
	return strings.TrimSpace(backendID) + ":" + strings.TrimSpace(canonicalID)
}

// BuildOpenAIModelsList converts registry rows into a stable, deduplicated
// OpenAI list. Ordering is by id then owned_by. owned_by is the backend kind.
func BuildOpenAIModelsList(models []BackendModel) OpenAIModelList {
	return buildOpenAIModelsList(models, nil)
}

func buildOpenAIModelsList(models []BackendModel, matches func(string, BackendModel) bool) OpenAIModelList {
	type key struct{ id, ownedBy string }
	seen := make(map[key]struct{}, len(models))
	data := make([]OpenAIModel, 0, len(models))
	add := func(id, ownedBy string) {
		k := key{id: id, ownedBy: ownedBy}
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		data = append(data, OpenAIModel{ID: id, Object: "model", OwnedBy: ownedBy})
	}
	for _, m := range models {
		backendID := strings.TrimSpace(m.BackendID)
		canonical := strings.TrimSpace(m.CanonicalID)
		if backendID == "" || canonical == "" {
			continue
		}
		ownedBy := strings.TrimSpace(m.Kind)
		if ownedBy == "" {
			ownedBy = backendID
		}
		add(openAIModelID(backendID, canonical), ownedBy)
		if matches != nil {
			if matches(canonical, m) {
				add(canonical, ownedBy)
			}
			if native := strings.TrimSpace(m.NativeID); native != canonical && matches(native, m) {
				add(native, ownedBy)
			}
		}
	}
	slices.SortFunc(data, func(a, b OpenAIModel) int {
		if c := strings.Compare(a.ID, b.ID); c != 0 {
			return c
		}
		return strings.Compare(a.OwnedBy, b.OwnedBy)
	})
	if data == nil {
		data = []OpenAIModel{}
	}
	return OpenAIModelList{Object: "list", Data: data}
}

func (r *Registry) marshalModelsList(models []BackendModel, namedPrefixes routing.PrefixSet) ([]byte, error) {
	if namedPrefixes == nil {
		return MarshalOpenAIModelsListJSON(models)
	}
	list := buildOpenAIModelsList(models, func(id string, row BackendModel) bool {
		if id == "" || namedPrefixes.ResolveInlineOrDefault(id, "").Origin == routing.RouteOriginExplicit {
			return false
		}
		resolved := r.resolveNamedModel(id)
		return resolved.BackendID == row.BackendID && resolved.CanonicalID == row.CanonicalID && resolved.ExactSelector() != ""
	})
	return jsoncodec.Marshal(list)
}

// MarshalOpenAIModelsListJSON returns the pinned JSON body for GET /v1/models.
func MarshalOpenAIModelsListJSON(models []BackendModel) ([]byte, error) {
	return jsoncodec.Marshal(BuildOpenAIModelsList(models))
}
