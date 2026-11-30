package provider

import "testing"

// TestEpisodeIdentityKeepsSeriesFallback covers the catalog merge: an episode
// whose own provider ID is not present in Plex must still be matchable by the
// series identity and season/episode coordinates.
func TestEpisodeIdentityKeepsSeriesFallback(t *testing.T) {
	host := mediaIdentity{MediaType: "episode", Provider: "tmdb", ExternalID: "999"}
	catalog := mediaIdentity{
		MediaType: "episode", Provider: "tmdb", ExternalID: "999",
		SeasonNumber: 2, EpisodeNumber: 7,
		SeriesProvider: "tvdb", SeriesExternalID: "121361",
	}
	merged := mergeCatalogIdentity(host, catalog)
	if merged.SeasonNumber != 2 || merged.EpisodeNumber != 7 || merged.SeriesProvider != "tvdb" || merged.SeriesExternalID != "121361" {
		t.Fatalf("merged episode identity = %+v", merged)
	}
	media := mediaForIdentity(merged)
	if media.GetSeriesExternalIds()["tvdb"] != "121361" {
		t.Fatalf("series fallback IDs = %v, want tvdb 121361", media.GetSeriesExternalIds())
	}
	// A movie merge must not gain episode-only fields.
	movie := mergeCatalogIdentity(mediaIdentity{MediaType: "movie", Provider: "imdb", ExternalID: "tt0113277"}, catalog)
	if movie.SeriesProvider != "" || movie.SeasonNumber != 0 {
		t.Fatalf("movie identity gained episode fields: %+v", movie)
	}
}

func TestNormalizeNamespaceRejectsUnsupportedIdentifiers(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"TMDB", "tmdb"}, {" imdb ", "imdb"}, {"tvdb", "tvdb"}, {"title", ""}, {"", ""},
	} {
		if got := normalizeNamespace(tc.input); got != tc.want {
			t.Errorf("normalizeNamespace(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}
