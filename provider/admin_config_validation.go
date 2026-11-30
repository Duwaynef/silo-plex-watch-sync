package provider

import (
	"context"
	"errors"
	"fmt"
	"strconv"
)

const maxProfileMappings = 200

// validateOutgoingMappings normalizes and verifies the Silo profile → Plex
// account mappings before they are persisted. It returns a copy, so callers
// never mutate the request while validating it.
func (s *Server) validateOutgoingMappings(ctx context.Context, owner plexAccount, previous, mappings []outboundMapping) ([]outboundMapping, error) {
	serverChoices, homeChoices := map[string]plexAccountChoice{}, map[string]plexAccountChoice{}
	ambiguousServer, ambiguousHome := map[string]bool{}, map[string]bool{}
	if choices, err := s.listAdminPlexAccounts(ctx, owner.token, owner.url); err == nil {
		serverChoices, homeChoices, ambiguousServer, ambiguousHome = indexPlexAccountChoices(choices)
	}
	existing := indexProfileMappings(previous)
	seenSilo, seenPlex := map[string]bool{}, map[string]bool{}
	normalized := make([]outboundMapping, len(mappings))
	copy(normalized, mappings)
	for index := range normalized {
		mapping := &normalized[index]
		if mapping.PlexAccountType == "" {
			mapping.PlexAccountType = "shared"
		}
		if err := normalizeMappingChoice(mapping, serverChoices, homeChoices, ambiguousServer, ambiguousHome); err != nil {
			return nil, err
		}
		if mapping.PlexAccountType == "home" && mapping.PlexHomePIN == "" {
			if prior, ok := existing[mapping.UserID+":"+mapping.ProfileID]; ok &&
				prior.PlexAccountID == mapping.PlexAccountID && prior.PlexAccountType == "home" {
				mapping.PlexHomePIN = prior.PlexHomePIN
			}
		}
		if err := validateMappingIdentity(*mapping, seenSilo, seenPlex); err != nil {
			return nil, err
		}
		target, err := s.resolveMappedAccount(ctx, owner.token, *mapping, owner.url)
		if err != nil || target.pmsToken == "" {
			return nil, errors.New(mappingVerificationMessage(mapping.PlexAccountID, mapping.PlexAccountType, err))
		}
	}
	if len(normalized) > maxProfileMappings {
		return nil, fmt.Errorf("the %d-mapping limit has been exceeded", maxProfileMappings)
	}
	return normalized, nil
}

func indexPlexAccountChoices(choices []plexAccountChoice) (server, home map[string]plexAccountChoice, ambiguousServer, ambiguousHome map[string]bool) {
	server = make(map[string]plexAccountChoice, len(choices))
	home = make(map[string]plexAccountChoice, len(choices))
	ambiguousServer, ambiguousHome = map[string]bool{}, map[string]bool{}
	serverAliases, homeAliases := map[string][]plexAccountChoice{}, map[string][]plexAccountChoice{}
	for _, choice := range choices {
		target := server
		aliases := serverAliases
		ambiguous := ambiguousServer
		if choice.Home {
			target = home
			aliases = homeAliases
			ambiguous = ambiguousHome
		}
		if _, exists := target[choice.AccountID]; exists {
			ambiguous[choice.AccountID] = true
		}
		target[choice.AccountID] = choice
		for _, accountID := range choice.AccountIDs {
			if accountID != choice.AccountID {
				aliases[accountID] = append(aliases[accountID], choice)
			}
			if canonical, exists := target[accountID]; exists && canonical.AccountID != choice.AccountID {
				ambiguous[accountID] = true
			}
		}
	}
	addAliases := func(target map[string]plexAccountChoice, aliases map[string][]plexAccountChoice, ambiguous map[string]bool) {
		for accountID, candidates := range aliases {
			if ambiguous[accountID] || len(candidates) != 1 {
				ambiguous[accountID] = true
				continue
			}
			if canonical, exists := target[accountID]; exists && canonical.AccountID != candidates[0].AccountID {
				ambiguous[accountID] = true
				continue
			}
			target[accountID] = candidates[0]
		}
	}
	addAliases(server, serverAliases, ambiguousServer)
	addAliases(home, homeAliases, ambiguousHome)
	return server, home, ambiguousServer, ambiguousHome
}

func indexProfileMappings(mappings []outboundMapping) map[string]outboundMapping {
	index := make(map[string]outboundMapping, len(mappings))
	for _, mapping := range mappings {
		index[mapping.UserID+":"+mapping.ProfileID] = mapping
	}
	return index
}

// normalizeMappingChoice resolves an account ID that the UI may have sent
// under either ID space (Plex Home switch ID or PMS account ID) and upgrades
// the type when the directory proves a more specific one.
func normalizeMappingChoice(mapping *outboundMapping, server, home map[string]plexAccountChoice, ambiguousServer, ambiguousHome map[string]bool) error {
	_, hasServerChoice := server[mapping.PlexAccountID]
	if (mapping.PlexAccountType == "home" && ambiguousHome[mapping.PlexAccountID]) ||
		(mapping.PlexAccountType != "home" && (ambiguousServer[mapping.PlexAccountID] ||
			(!hasServerChoice && ambiguousHome[mapping.PlexAccountID]))) {
		return errors.New("ambiguous Plex account ID; select the canonical account ID")
	}
	choice, ok := server[mapping.PlexAccountID]
	if mapping.PlexAccountType == "home" {
		choice, ok = home[mapping.PlexAccountID]
	} else if mapping.PlexAccountType != "owner" && !ok {
		choice, ok = home[mapping.PlexAccountID]
	}
	if !ok {
		return nil
	}
	mapping.PlexAccountID = choice.AccountID
	switch {
	case choice.Owner:
		mapping.PlexAccountType = "owner"
	case choice.Home && mapping.PlexAccountType == "shared":
		mapping.PlexAccountType = "home"
	}
	return nil
}

func validateMappingIdentity(mapping outboundMapping, seenSilo, seenPlex map[string]bool) error {
	if mapping.UserID == "" || mapping.ProfileID == "" || mapping.PlexAccountID == "" {
		return errors.New("each mapping must include a Silo account, Silo profile, and Plex account ID")
	}
	if mapping.PlexAccountType != "shared" && mapping.PlexAccountType != "home" && mapping.PlexAccountType != "owner" {
		return errors.New("unknown Plex account type")
	}
	id, err := strconv.ParseInt(mapping.PlexAccountID, 10, 64)
	if err != nil || id < 1 {
		return errors.New("invalid Plex account ID: expected a positive integer")
	}
	siloKey := mapping.UserID + ":" + mapping.ProfileID
	plexKey := mapping.PlexAccountType + ":" + mapping.PlexAccountID
	if seenSilo[siloKey] || seenPlex[plexKey] {
		return errors.New("each Silo profile and each Plex account can appear only once")
	}
	seenSilo[siloKey], seenPlex[plexKey] = true, true
	return nil
}

// applySettingsFlags applies the optional live-sync switches. The caller owns
// revision bumping so a combined config save still advances it exactly once.
func applySettingsFlags(state *adminSyncState, input adminSyncConfigRequest) error {
	if input.ExportEnabled != nil {
		if *input.ExportEnabled && (state.MappingReview || len(state.Mappings) == 0 || state.OwnerToken == "") {
			return errors.New("connect Plex and save at least one verified profile mapping first")
		}
		state.ExportEnabled = input.ExportEnabled
	}
	if input.DryRun != nil {
		state.DryRun = *input.DryRun
	}
	if input.UseFirstPlexMatch != nil {
		state.UseFirstPlexMatch = *input.UseFirstPlexMatch
	}
	return nil
}

func settingsFlagsChanged(input adminSyncConfigRequest) bool {
	return input.ExportEnabled != nil || input.DryRun != nil || input.UseFirstPlexMatch != nil
}
