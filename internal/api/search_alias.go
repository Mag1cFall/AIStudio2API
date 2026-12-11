package api

import "github.com/Mag1cFall/AIStudio2API/internal/aistudio"

func (s *server) searchSettings() (modelAliases, googleSearch bool) {
	if s.config.SearchSettings == nil {
		return true, false
	}
	return s.config.SearchSettings()
}

func (s *server) searchModels(models []aistudio.Model) []aistudio.Model {
	aliases, _ := s.searchSettings()
	if aliases {
		return aistudio.ModelsWithSearchAliases(models)
	}
	return models
}

func (s *server) prepareSearch(request aistudio.GenerateRequest) aistudio.GenerateRequest {
	aliases, search := s.searchSettings()
	return aistudio.ResolveSearchGenerateRequest(request, aliases, search)
}
