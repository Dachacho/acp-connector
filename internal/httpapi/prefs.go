package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Dachacho/acp-connector/internal/store"
)

type preferences struct {
	Pins        []string `json:"pinnedModels"`
	Provider    string   `json:"defaultDelegateProvider"`
	Model       string   `json:"defaultDelegateModel"`
	GitProvider string   `json:"gitProvider"`
	GitModel    string   `json:"gitModel"`
}

func (s *Server) preferences() (preferences, error) {
	values, err := s.store.ListPrefs()
	p := preferences{
		Pins:        []string{},
		Provider:    values[store.PrefDefaultDelegateProvider],
		Model:       values[store.PrefDefaultDelegateModel],
		GitProvider: values[store.PrefGitProvider],
		GitModel:    values[store.PrefGitModel],
	}
	if raw := values[store.PrefPinnedModels]; raw != "" {
		err = json.Unmarshal([]byte(raw), &p.Pins)
	}
	return p, err
}

func (p preferences) worker() (string, string) {
	name := providerAlias(p.Provider)
	if name == "" {
		name = store.ProviderOpenCode
	}
	return name, firstNonEmpty(p.Model, defaultModel(name))
}

func (p preferences) gitHelper() (string, string) {
	return providerAlias(p.GitProvider), strings.TrimSpace(p.GitModel)
}

func (s *Server) handlePrefs(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPatch {
		var patch struct {
			Pins        *[]string `json:"pinnedModels"`
			Provider    *string   `json:"defaultDelegateProvider"`
			Model       *string   `json:"defaultDelegateModel"`
			GitProvider *string   `json:"gitProvider"`
			GitModel    *string   `json:"gitModel"`
		}
		if err := decodeJSONLimit(w, r, &patch, 32768); err != nil {
			writeError(w, 400, err.Error())
			return
		}
		changes := map[string]string{}
		if patch.Pins != nil {
			if len(*patch.Pins) > 12 {
				writeError(w, 400, "at most 12 pins")
				return
			}
			for _, key := range *patch.Pins {
				name, id, ok := strings.Cut(key, "::")
				if !ok || name == "" || id == "" {
					writeError(w, 400, "expected provider::baseId")
					return
				}
			}
			data, _ := json.Marshal(*patch.Pins)
			changes[store.PrefPinnedModels] = string(data)
		}
		if patch.Provider != nil {
			changes[store.PrefDefaultDelegateProvider] = strings.TrimSpace(*patch.Provider)
		}
		if patch.Model != nil {
			changes[store.PrefDefaultDelegateModel] = strings.TrimSpace(*patch.Model)
		}
		if patch.GitProvider != nil {
			changes[store.PrefGitProvider] = strings.TrimSpace(*patch.GitProvider)
		}
		if patch.GitModel != nil {
			changes[store.PrefGitModel] = strings.TrimSpace(*patch.GitModel)
		}
		if err := s.store.SetPrefs(changes); err != nil {
			writeError(w, 500, err.Error())
			return
		}
	}
	p, err := s.preferences()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, p)
}
