package pgstore

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"ota-platform/internal/execstate"
)

// CoordinationStore is the executor's memory: the cards (Owner) and what the
// campaigns send.
type CoordinationStore struct {
	*Owner

	profiles sync.Map // profileID -> json.RawMessage
	commands sync.Map // campaignID -> []execstate.CampaignCommandCache
	params   sync.Map // campaignID -> *execstate.CampaignParams
}

// NewCoordinationStore creates a new executor CoordinationStore.
func NewCoordinationStore(owner *Owner) *CoordinationStore {
	return &CoordinationStore{Owner: owner}
}

// GetCachedProfile retrieves a profile from the process-local cache.
// Returns execstate.ErrCacheMiss on cache miss.
func (s *CoordinationStore) GetCachedProfile(_ context.Context, profileID string, out interface{}) error {
	v, ok := s.profiles.Load(profileID)
	if !ok {
		return execstate.ErrCacheMiss
	}
	raw := v.(json.RawMessage)
	return json.Unmarshal(raw, out)
}

// CacheProfile stores a profile in the process-local cache as JSON.
func (s *CoordinationStore) CacheProfile(_ context.Context, profileID string, profile interface{}) error {
	data, err := json.Marshal(profile)
	if err != nil {
		return fmt.Errorf("marshal profile: %w", err)
	}
	s.profiles.Store(profileID, json.RawMessage(data))
	return nil
}

// GetCachedCampaignParams retrieves cached campaign parameters.
// Returns (nil, nil) on cache miss.
func (s *CoordinationStore) GetCachedCampaignParams(_ context.Context, campaignID string) (*execstate.CampaignParams, error) {
	v, ok := s.params.Load(campaignID)
	if !ok {
		return nil, nil
	}
	return v.(*execstate.CampaignParams), nil
}

// CacheCampaignParams stores campaign parameters in the process-local cache.
func (s *CoordinationStore) CacheCampaignParams(_ context.Context, campaignID string, params *execstate.CampaignParams) error {
	s.params.Store(campaignID, params)
	return nil
}

// GetCampaignCommands retrieves cached campaign commands.
// Returns (nil, nil) on cache miss.
func (s *CoordinationStore) GetCampaignCommands(_ context.Context, campaignID string) ([]execstate.CampaignCommandCache, error) {
	v, ok := s.commands.Load(campaignID)
	if !ok {
		return nil, nil
	}
	return v.([]execstate.CampaignCommandCache), nil
}

// CacheCampaignCommands stores campaign commands in the process-local cache.
func (s *CoordinationStore) CacheCampaignCommands(_ context.Context, campaignID string, cmds []execstate.CampaignCommandCache) error {
	s.commands.Store(campaignID, cmds)
	return nil
}
