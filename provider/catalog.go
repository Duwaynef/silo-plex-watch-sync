package provider

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtimehost"
)

type mediaIdentity struct {
	MediaType  string `json:"media_type"`
	Provider   string `json:"provider"`
	ExternalID string `json:"external_id"`
	TMDBID     string `json:"tmdb_id,omitempty"`
	// Episodes without their own provider IDs are matched through their series.
	SeriesProvider   string `json:"series_provider,omitempty"`
	SeriesExternalID string `json:"series_external_id,omitempty"`
	SeasonNumber     int    `json:"season_number,omitempty"`
	EpisodeNumber    int    `json:"episode_number,omitempty"`
}

// mediaForIdentity builds the Plex matching input for a Silo catalog item.
func mediaForIdentity(identity mediaIdentity) *pluginv1.WatchSyncMedia {
	mediaType := pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE
	if identity.MediaType == "episode" {
		mediaType = pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE
	}
	media := &pluginv1.WatchSyncMedia{MediaType: mediaType}
	if identity.Provider != "" && identity.ExternalID != "" {
		media.ExternalIds = map[string]string{identity.Provider: identity.ExternalID}
	}
	if identity.MediaType == "movie" && identity.TMDBID != "" && media.ExternalIds["tmdb"] == "" {
		if media.ExternalIds == nil {
			media.ExternalIds = make(map[string]string)
		}
		media.ExternalIds["tmdb"] = identity.TMDBID
	}
	if identity.SeriesProvider != "" && identity.SeriesExternalID != "" {
		media.SeriesExternalIds = map[string]string{identity.SeriesProvider: identity.SeriesExternalID}
		media.SeasonNumber = int32(identity.SeasonNumber)
		media.EpisodeNumber = int32(identity.EpisodeNumber)
	}
	return media
}

func normalizeNamespace(namespace string) string {
	switch strings.ToLower(strings.TrimSpace(namespace)) {
	case "imdb", "tmdb", "tvdb":
		return strings.ToLower(strings.TrimSpace(namespace))
	default:
		return ""
	}
}

// lookupAdminMedia resolves a Silo catalog ID to Plex-matchable provider IDs.
// Older Silo servers do not implement the RuntimeHost ListLibraryMedia call, so
// the administrator catalog API is used as a fallback when a key is configured.
func (s *Server) lookupAdminMedia(ctx context.Context, mediaID, title string) (mediaIdentity, error) {
	identity, hostErr := s.lookupAdminMediaFromHost(ctx, mediaID, title)
	if hostErr == nil {
		if s.configuredSiloAPIKey() != "" {
			if mediaIdentity, apiErr := s.lookupAdminMediaFromCatalogAPI(ctx, mediaID); apiErr == nil {
				identity = mergeCatalogIdentity(identity, mediaIdentity)
			}
		}
		return identity, nil
	}
	if s.configuredSiloAPIKey() == "" {
		return mediaIdentity{}, hostErr
	}
	identity, apiErr := s.lookupAdminMediaFromCatalogAPI(ctx, mediaID)
	if apiErr != nil {
		return mediaIdentity{}, hostErr
	}
	return identity, nil
}

// mergeCatalogIdentity enriches the host identity with catalog fields the host
// listing does not expose. For episodes it keeps the series identity the host
// did not supply, which Plex matching needs when the episode's own provider ID
// is not present in the Plex library.
func mergeCatalogIdentity(host, catalog mediaIdentity) mediaIdentity {
	if catalog.MediaType != host.MediaType {
		return host
	}
	if catalog.TMDBID != "" {
		host.TMDBID = catalog.TMDBID
	}
	if host.MediaType != "episode" {
		return host
	}
	if catalog.SeasonNumber != 0 || catalog.EpisodeNumber != 0 {
		host.SeasonNumber = catalog.SeasonNumber
		host.EpisodeNumber = catalog.EpisodeNumber
	}
	if host.SeriesProvider == "" && catalog.SeriesProvider != "" {
		host.SeriesProvider = catalog.SeriesProvider
		host.SeriesExternalID = catalog.SeriesExternalID
	}
	return host
}

type adminCatalogItem struct {
	ContentID     string `json:"content_id"`
	Type          string `json:"type"`
	ImdbID        string `json:"imdb_id"`
	TmdbID        string `json:"tmdb_id"`
	TvdbID        string `json:"tvdb_id"`
	SeriesID      string `json:"series_id"`
	SeasonNumber  *int   `json:"season_number"`
	EpisodeNumber *int   `json:"episode_number"`
}

func (s *Server) lookupAdminMediaFromCatalogAPI(ctx context.Context, mediaID string) (mediaIdentity, error) {
	items, err := s.adminCatalogItems(ctx, mediaID)
	if err != nil {
		return mediaIdentity{}, err
	}
	var found *adminCatalogItem
	for index := range items {
		if items[index].ContentID == mediaID {
			found = &items[index]
			break
		}
	}
	if found == nil {
		return mediaIdentity{}, errors.New("could not find Silo media by its exact catalog ID")
	}
	switch found.Type {
	case "movie":
		provider, id := bestProviderID(found.ImdbID, found.TmdbID, found.TvdbID)
		if provider == "" {
			return mediaIdentity{}, errors.New("no supported external identifier for the Silo media")
		}
		return mediaIdentity{MediaType: "movie", Provider: provider, ExternalID: id, TMDBID: strings.TrimSpace(found.TmdbID)}, nil
	case "episode":
		identity := mediaIdentity{MediaType: "episode", TMDBID: strings.TrimSpace(found.TmdbID)}
		if found.SeasonNumber != nil {
			identity.SeasonNumber = *found.SeasonNumber
		}
		if found.EpisodeNumber != nil {
			identity.EpisodeNumber = *found.EpisodeNumber
		}
		if provider, id := bestProviderID(found.ImdbID, found.TmdbID, found.TvdbID); provider != "" {
			identity.Provider, identity.ExternalID = provider, id
			return identity, nil
		}
		// Episodes often carry no provider ID of their own; the series does.
		if found.SeriesID == "" {
			return mediaIdentity{}, errors.New("no matching series available for the Silo episode")
		}
		series, err := s.adminCatalogItems(ctx, found.SeriesID)
		if err != nil {
			return mediaIdentity{}, err
		}
		for _, item := range series {
			if item.ContentID != found.SeriesID {
				continue
			}
			provider, id := bestProviderID(item.ImdbID, item.TmdbID, item.TvdbID)
			if provider == "" {
				return mediaIdentity{}, errors.New("no supported external identifier for the Silo series")
			}
			identity.SeriesProvider, identity.SeriesExternalID = provider, id
			if identity.TMDBID == "" && provider == "tmdb" {
				identity.TMDBID = id
			}
			return identity, nil
		}
		return mediaIdentity{}, errors.New("could not find the Silo series by its catalog ID")
	default:
		return mediaIdentity{}, errors.New("unsupported Silo media type")
	}
}

func (s *Server) adminCatalogItems(ctx context.Context, contentID string) ([]adminCatalogItem, error) {
	body, _, status, err := s.proxyAdminSiloAPI(ctx, "/admin/catalog/items", map[string]string{"content_ids": contentID, "limit": "200"})
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, errors.New("request rejected by the Silo catalog API")
	}
	var payload struct {
		Items []adminCatalogItem `json:"items"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, errors.New("invalid response from the Silo catalog")
	}
	return payload.Items, nil
}

// bestProviderID picks the identifier Plex matching prefers.
func bestProviderID(imdb, tmdb, tvdb string) (string, string) {
	for _, candidate := range []struct{ name, value string }{{"imdb", imdb}, {"tmdb", tmdb}, {"tvdb", tvdb}} {
		if value := strings.TrimSpace(candidate.value); value != "" {
			return candidate.name, value
		}
	}
	return "", ""
}

func (s *Server) lookupAdminMediaFromHost(ctx context.Context, mediaID, title string) (mediaIdentity, error) {
	host := s.host()
	if host == nil {
		return mediaIdentity{}, errors.New("could not reach the Silo catalog service")
	}
	pageToken := ""
	for page := 0; page < 20; page++ {
		response, err := host.ListLibraryMedia(ctx, runtimehost.ListLibraryMediaRequest{Query: title, PageSize: 200, PageToken: pageToken})
		if err != nil {
			return mediaIdentity{}, err
		}
		for _, item := range response.Items {
			if item.MediaID != mediaID {
				continue
			}
			namespace := normalizeNamespace(item.ExternalProvider)
			if namespace == "" || item.ExternalID == "" {
				return mediaIdentity{}, errors.New("no supported external identifier for the Silo media")
			}
			identity := mediaIdentity{MediaType: strings.ToLower(item.MediaType), Provider: namespace, ExternalID: item.ExternalID}
			if namespace == "tmdb" {
				identity.TMDBID = item.ExternalID
			}
			return identity, nil
		}
		if response.NextPageToken == "" {
			break
		}
		if response.NextPageToken == pageToken || page == 19 {
			return mediaIdentity{}, errors.New("invalid or excessive pagination in Silo media lookup")
		}
		pageToken = response.NextPageToken
	}
	return mediaIdentity{}, errors.New("could not find Silo media by its exact catalog ID")
}
