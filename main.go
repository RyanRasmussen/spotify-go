package spotifyplaylistsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/compute/metadata"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	secretmanagerpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"cloud.google.com/go/storage"
	"github.com/GoogleCloudPlatform/functions-framework-go/functions"
	"google.golang.org/api/googleapi"
)

// Config holds spotify api credentials
type Config struct {
	ClientID string
	ClientSecret string
	RefreshToken string
}

// SpotifyTokenResponse represents OAuth token response
type SpotifyTokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType string `json:"token_type"`
	ExpiresIn int `json:"expires_in"`
	// RefreshToken is set when Spotify rotates the refresh token during a refresh.
	// As of 2026-07-20 Spotify may rotate refresh tokens, and clients must persist
	// the new value. See https://developer.spotify.com/blog/2026-06-18-refresh-token-expiration
	RefreshToken string `json:"refresh_token"`
}

// Track represents a Spotify track
type Track struct {
	ID string
	Name string
	Artists []string
	AddedAt time.Time
	URI string
}

// Playlist represents a Spotify playlist
type Playlist struct {
	ID string
	Name string
	// TrackCount is populated only when the playlist came from a list response,
	// and is used to pick between same-named candidates.
	TrackCount int
}

// errAlreadyClaimed reports that another writer created the month's state object
// between our read and our write.
var errAlreadyClaimed = errors.New("playlist state object already claimed")

func init() {
	functions.HTTP("SpotifyPlaylistSync", SpotifyPlaylistSync)
}

// SpotifyPlaylistSync is the main Cloud Function entry point
func SpotifyPlaylistSync(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Load config from env variables
	config := Config{
		ClientID: os.Getenv("SPOTIFY_CLIENT_ID"),
		ClientSecret: os.Getenv("SPOTIFY_CLIENT_SECRET"),
		RefreshToken: os.Getenv("SPOTIFY_REFRESH_TOKEN"),
	}

	if config.ClientID == "" || config.ClientSecret == "" {
		http.Error(w, "Missing Spotify credentials in environment variables", http.StatusInternalServerError)
		return
	}

	// Spotify now rotates refresh tokens, so the source of truth is the
	// Secret Manager secret (read latest here, write new versions on rotation).
	// The env var is only a bootstrap fallback for local runs.
	secretName := refreshTokenSecretName()
	projectID, err := resolveProjectID(ctx)
	projectErr := err
	var smClient *secretmanager.Client
	if err != nil {
		log.Printf("warning: %v; falling back to SPOTIFY_REFRESH_TOKEN env var (rotated tokens will not persist)", err)
	} else if smClient, err = secretmanager.NewClient(ctx); err != nil {
		log.Printf("warning: could not create Secret Manager client: %v; falling back to env var", err)
		smClient = nil
	} else {
		defer smClient.Close()
		if latest, rerr := readLatestRefreshToken(ctx, smClient, projectID, secretName); rerr != nil {
			log.Printf("warning: could not read latest '%s' secret: %v; falling back to env var", secretName, rerr)
		} else if latest != "" {
			config.RefreshToken = latest
		}
	}

	if config.RefreshToken == "" {
		http.Error(w, "Missing Spotify refresh token", http.StatusInternalServerError)
		return
	}

	// The month -> playlist ID mapping lives in GCS and is the source of truth for
	// which playlist to write to. Unlike the Secret Manager client above, there is
	// no safe degraded mode here: without the mapping this would fall back to
	// resolving by name, which is exactly what created duplicate playlists.
	stateBucket := playlistStateBucket(projectID)
	if projectErr != nil && os.Getenv("PLAYLIST_STATE_BUCKET") == "" {
		http.Error(w, fmt.Sprintf("Cannot determine playlist state bucket: %v (set PLAYLIST_STATE_BUCKET or GOOGLE_CLOUD_PROJECT)", projectErr), http.StatusInternalServerError)
		return
	}
	storageClient, err := storage.NewClient(ctx)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to create Cloud Storage client: %v", err), http.StatusInternalServerError)
		return
	}
	defer storageClient.Close()

	// Get Access token
	accessToken, newRefreshToken, err := getAccessToken(ctx, config)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to get access token: %v", err), http.StatusInternalServerError)
		return
	}

	// Persist a rotated refresh token so future runs keep working.
	if newRefreshToken != "" && newRefreshToken != config.RefreshToken {
		switch {
		case smClient == nil:
			log.Printf("warning: Spotify rotated the refresh token but Secret Manager is unavailable; the new token will be lost. Set GOOGLE_CLOUD_PROJECT and grant Secret Manager write access.")
		default:
			if aerr := addRefreshTokenVersion(ctx, smClient, projectID, secretName, newRefreshToken); aerr != nil {
				log.Printf("warning: failed to persist rotated refresh token to '%s': %v", secretName, aerr)
			} else {
				log.Printf("persisted rotated Spotify refresh token as a new version of '%s'", secretName)
			}
		}
	}

	// Get current user ID
	userID, err := getCurrentUserID(ctx, accessToken)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to get user ID: %v", err), http.StatusInternalServerError)
		return
	}

	// Get liked songs from current month
	likedSongs, err := getLikedSongsFromCurrentMonth(ctx, accessToken)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to get liked songs: %v", err), http.StatusInternalServerError)
		return
	}

	if len(likedSongs) == 0 {
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "No liked songs found for current month")
		return
	}

	// Resolve this month's playlist. Derive the display name and the storage key
	// from one instant so they can never disagree across a month boundary.
	now := time.Now().UTC()
	playlistName := monthlyPlaylistName(now)
	playlist, err := resolveMonthlyPlaylist(ctx, accessToken, userID, playlistName, storageClient, stateBucket, monthlyStateKey(now))
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to resolve playlist: %v", err), http.StatusInternalServerError)
		return
	}

	// Get existing tracks in playlist
	existingTracks, err := getPlaylistTracks(ctx, accessToken, playlist.ID)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to get playlist tracks: %v", err), http.StatusInternalServerError)
		return
	}

	// Filter out songs already in playlist
	newSongs := filterNewSongs(likedSongs, existingTracks)

	if len(newSongs) == 0 {
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "All liked songs already in playlist '%s'", playlistName)
		return
	}

	// Add new songs to playlist
	err = addTracksToPlaylist(ctx, accessToken, playlist.ID, newSongs)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to add tracks: %v", err), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, "Successfully added %d songs to playlist '%s'", len(newSongs), playlistName)
}

// getAccessToken exchanges the refresh token for an access token. It returns the
// access token and, when Spotify rotates it, a new refresh token (empty otherwise).
func getAccessToken(ctx context.Context, config Config) (string, string, error) {
	data := url.Values{}
	data.Set("grant_type", "refresh_token")
	data.Set("refresh_token", config.RefreshToken)

	req, err := http.NewRequestWithContext(ctx, "POST", "https://accounts.spotify.com/api/token", strings.NewReader(data.Encode()))
	if err != nil {
		return "", "", err
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(config.ClientID, config.ClientSecret)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		if strings.Contains(string(body), "invalid_grant") {
			return "", "", fmt.Errorf("refresh token expired or revoked (invalid_grant): Spotify refresh tokens now expire ~6 months after authorization and cannot be refreshed past that. Re-run oauth_setup.go to re-authenticate, then add the new value as a version of the '%s' secret. Details: %s", refreshTokenSecretName(), body)
		}
		return "", "", fmt.Errorf("token request failed: %s", body)
	}

	var tokenResp SpotifyTokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		return "", "", err
	}

	return tokenResp.AccessToken, tokenResp.RefreshToken, nil
}

// refreshTokenSecretName returns the Secret Manager secret name that stores the
// Spotify refresh token, overridable via SPOTIFY_REFRESH_TOKEN_SECRET.
func refreshTokenSecretName() string {
	if n := os.Getenv("SPOTIFY_REFRESH_TOKEN_SECRET"); n != "" {
		return n
	}
	return "spotify-refresh-token"
}

// resolveProjectID determines the GCP project ID at runtime.
func resolveProjectID(ctx context.Context) (string, error) {
	if p := os.Getenv("GOOGLE_CLOUD_PROJECT"); p != "" {
		return p, nil
	}
	if p := os.Getenv("GCP_PROJECT"); p != "" {
		return p, nil
	}
	if metadata.OnGCE() {
		return metadata.ProjectIDWithContext(ctx)
	}
	return "", fmt.Errorf("could not determine GCP project ID (set GOOGLE_CLOUD_PROJECT)")
}

// readLatestRefreshToken reads the latest version of the refresh-token secret.
func readLatestRefreshToken(ctx context.Context, client *secretmanager.Client, projectID, secretName string) (string, error) {
	name := fmt.Sprintf("projects/%s/secrets/%s/versions/latest", projectID, secretName)
	result, err := client.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: name})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(result.Payload.Data)), nil
}

// addRefreshTokenVersion stores a rotated refresh token as a new secret version.
func addRefreshTokenVersion(ctx context.Context, client *secretmanager.Client, projectID, secretName, token string) error {
	parent := fmt.Sprintf("projects/%s/secrets/%s", projectID, secretName)
	_, err := client.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{
		Parent:  parent,
		Payload: &secretmanagerpb.SecretPayload{Data: []byte(token)},
	})
	return err
}

// playlistStateBucket returns the GCS bucket holding the month -> playlist ID
// mapping, overridable via PLAYLIST_STATE_BUCKET.
func playlistStateBucket(projectID string) string {
	if b := os.Getenv("PLAYLIST_STATE_BUCKET"); b != "" {
		return b
	}
	return projectID + "-spotify-sync"
}

// monthlyStateKey returns the object name holding a given month's playlist ID.
func monthlyStateKey(t time.Time) string {
	return "playlists/" + t.Format("2006-01")
}

// readPlaylistID returns the playlist ID stored for a month. The object's first
// non-empty line is the ID; any remaining lines are human-readable context.
// storage.ErrObjectNotExist is returned unwrapped so callers can tell a cache
// miss apart from a storage failure - the two must never be handled the same way.
func readPlaylistID(ctx context.Context, client *storage.Client, bucket, key string) (string, error) {
	r, err := client.Bucket(bucket).Object(key).NewReader(ctx)
	if err != nil {
		return "", err
	}
	defer r.Close()

	data, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}

	for _, line := range strings.Split(string(data), "\n") {
		if id := strings.TrimSpace(line); id != "" {
			return id, nil
		}
	}
	return "", fmt.Errorf("state object gs://%s/%s is empty", bucket, key)
}

// writePlaylistID records the month's playlist ID, failing with errAlreadyClaimed
// if the object already exists. The precondition matters because max-instances is
// best-effort: two revisions can briefly overlap during a deploy.
func writePlaylistID(ctx context.Context, client *storage.Client, bucket, key, playlistID, displayName string) error {
	// Cancelling this context is how a partial write is abandoned without
	// committing an object.
	writeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	w := client.Bucket(bucket).Object(key).If(storage.Conditions{DoesNotExist: true}).NewWriter(writeCtx)
	w.ContentType = "text/plain; charset=utf-8"

	if _, err := fmt.Fprintf(w, "%s\n%s\n", playlistID, displayName); err != nil {
		cancel()
		return err
	}

	if err := w.Close(); err != nil {
		var apiErr *googleapi.Error
		if errors.As(err, &apiErr) && apiErr.Code == http.StatusPreconditionFailed {
			return errAlreadyClaimed
		}
		return err
	}
	return nil
}

// clearPlaylistID removes a month's mapping. Only ever called when Spotify has
// confirmed with a 404 that the playlist itself is gone.
func clearPlaylistID(ctx context.Context, client *storage.Client, bucket, key string) error {
	err := client.Bucket(bucket).Object(key).Delete(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil
	}
	return err
}

// playlistExists reports whether a playlist ID still resolves. It returns
// (false, nil) only on a 404; every other failure is returned as an error so the
// caller aborts rather than abandoning a mapping on a transient blip.
func playlistExists(ctx context.Context, accessToken, playlistID string) (bool, error) {
	apiURL := fmt.Sprintf("https://api.spotify.com/v1/playlists/%s?fields=id,name", url.PathEscape(playlistID))
	req, err := http.NewRequestWithContext(ctx, "GET", apiURL, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		body, _ := io.ReadAll(resp.Body)
		return false, fmt.Errorf("playlist lookup failed with %d: %s", resp.StatusCode, body)
	}
}

// pickCandidate chooses between same-named playlists: most tracks wins, ties
// broken on lowest ID so the choice is deterministic across runs. Only reached
// when the mapping was not seeded by hand.
func pickCandidate(candidates []Playlist) *Playlist {
	if len(candidates) == 0 {
		return nil
	}
	sorted := make([]Playlist, len(candidates))
	copy(sorted, candidates)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].TrackCount != sorted[j].TrackCount {
			return sorted[i].TrackCount > sorted[j].TrackCount
		}
		return sorted[i].ID < sorted[j].ID
	})
	return &sorted[0]
}

// getCurrentUserID gets the spotify user ID
func getCurrentUserID(ctx context.Context, accessToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", "https://api.spotify.com/v1/me", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}

	userId, ok := result["id"].(string)
	if !ok {
		return "", fmt.Errorf("user ID not found")
	}

	return userId, nil
}

// getLikedSongsFromCurrentMonth fetches liked songs from the current month
func getLikedSongsFromCurrentMonth(ctx context.Context, accessToken string) ([]Track, error) {
	now := time.Now()
	firstOfMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)

	var tracks []Track
	apiURL := "https://api.spotify.com/v1/me/tracks?limit=50"

	for apiURL != "" {
		req, err := http.NewRequestWithContext(ctx, "GET", apiURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()

		var result map[string]interface{}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			return nil, err
		}

		items, ok := result["items"].([]interface{})
		if !ok {
			break
		}

		for _, item := range items {
			itemMap := item.(map[string]interface{})
			addedAtStr := itemMap["added_at"].(string)
			addedAt, err := time.Parse(time.RFC3339, addedAtStr)
			if err != nil {
				continue
			}

			// Stop if we've gone past current month
			if addedAt.Before(firstOfMonth) {
				return tracks, nil
			}

			trackMap := itemMap["track"].(map[string]interface{})
			track := Track{
				ID: trackMap["id"].(string),
				Name: trackMap["name"].(string),
				URI: trackMap["uri"].(string),
				AddedAt: addedAt,
			}

			// extract artist names
			artists := trackMap["artists"].([]interface{})
			for _, artist := range artists {
				artistMap := artist.(map[string]interface{})
				track.Artists = append(track.Artists, artistMap["name"].(string))
			}

			tracks = append(tracks, track)
		}

		// Check for next page
		if next, ok := result["next"].(string); ok && next != "" {
			apiURL = next
		} else {
			apiURL = ""
		}
	}

	return tracks, nil
}

// monthlyPlaylistName generates playlist name ex. October '25. It takes the
// time rather than calling time.Now() so the display name and the storage key
// are always derived from the same instant.
func monthlyPlaylistName(t time.Time) string {
	return t.Format("January '06")
}

// resolveMonthlyPlaylist returns the playlist for the current month, using the
// GCS mapping as the source of truth.
//
// The name scan is only a fallback for a cache miss. It is also the recovery
// path: if a run ever dies between creating a playlist and recording its ID, the
// next run finds that playlist by name and adopts it, so the state self-heals.
//
// This function never deletes or unfollows a Spotify playlist. The monthly
// playlist may be downloaded for offline use, so silently repointing at a
// different one is worse than failing outright - hence a storage error aborts the
// run rather than falling through to create.
func resolveMonthlyPlaylist(ctx context.Context, accessToken, userID, playlistName string, sc *storage.Client, bucket, key string) (*Playlist, error) {
	storedID, err := readPlaylistID(ctx, sc, bucket, key)
	switch {
	case err == nil:
		exists, cerr := playlistExists(ctx, accessToken, storedID)
		if cerr != nil {
			return nil, fmt.Errorf("could not verify stored playlist %s from gs://%s/%s: %w", storedID, bucket, key, cerr)
		}
		if exists {
			log.Printf("using playlist %s for '%s' (from gs://%s/%s)", storedID, playlistName, bucket, key)
			return &Playlist{ID: storedID, Name: playlistName}, nil
		}
		log.Printf("WARNING: stored playlist %s for '%s' no longer exists (404); clearing gs://%s/%s and re-resolving", storedID, playlistName, bucket, key)
		if derr := clearPlaylistID(ctx, sc, bucket, key); derr != nil {
			return nil, fmt.Errorf("could not clear stale mapping gs://%s/%s: %w", bucket, key, derr)
		}
	case errors.Is(err, storage.ErrObjectNotExist):
		log.Printf("no stored playlist for '%s' at gs://%s/%s; resolving by name", playlistName, bucket, key)
	default:
		// Never treat a storage failure as "not found" - that is the old
		// fall-through-and-create bug in a new costume.
		return nil, fmt.Errorf("could not read gs://%s/%s: %w", bucket, key, err)
	}

	candidates, err := findPlaylistsByName(ctx, accessToken, userID, playlistName)
	if err != nil {
		return nil, err
	}

	var chosen *Playlist
	switch {
	case len(candidates) == 0:
		chosen, err = createPlaylist(ctx, accessToken, playlistName)
		if err != nil {
			return nil, err
		}
		log.Printf("created playlist %s for '%s'", chosen.ID, playlistName)
	case len(candidates) == 1:
		chosen = &candidates[0]
		log.Printf("adopted existing playlist %s for '%s'", chosen.ID, playlistName)
	default:
		chosen = pickCandidate(candidates)
		log.Printf("WARNING: %d playlists named '%s' are owned by %s; adopting %s (%d tracks).",
			len(candidates), playlistName, userID, chosen.ID, chosen.TrackCount)
		for _, c := range candidates {
			log.Printf("WARNING:   candidate %s (%d tracks)", c.ID, c.TrackCount)
		}
		log.Printf("WARNING: to pick a different one, run: printf '<PLAYLIST_ID>\\n%s\\n' | gcloud storage cp - gs://%s/%s", playlistName, bucket, key)
	}

	if err := writePlaylistID(ctx, sc, bucket, key, chosen.ID, playlistName); err != nil {
		if !errors.Is(err, errAlreadyClaimed) {
			return nil, fmt.Errorf("could not record playlist %s at gs://%s/%s: %w", chosen.ID, bucket, key, err)
		}
		// Another writer got there first. Defer to it rather than repointing.
		winnerID, rerr := readPlaylistID(ctx, sc, bucket, key)
		if rerr != nil {
			return nil, fmt.Errorf("gs://%s/%s was claimed concurrently but could not be re-read: %w", bucket, key, rerr)
		}
		if winnerID != chosen.ID {
			log.Printf("WARNING: gs://%s/%s was claimed concurrently; deferring to playlist %s. Playlist %s is now unused - delete it by hand if it is empty.",
				bucket, key, winnerID, chosen.ID)
			return &Playlist{ID: winnerID, Name: playlistName}, nil
		}
	}

	return chosen, nil
}

// findPlaylistsByName returns every playlist owned by userID whose name matches
// exactly. It collects all matches rather than the first, so duplicates surface
// to the caller instead of being picked arbitrarily by page order.
func findPlaylistsByName(ctx context.Context, accessToken, userID, playlistName string) ([]Playlist, error) {
	var matches []Playlist
	apiURL := "https://api.spotify.com/v1/me/playlists?limit=50"

	for apiURL != "" {
		req, err := http.NewRequestWithContext(ctx, "GET", apiURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			return nil, fmt.Errorf("playlist list request failed with %d: %s", resp.StatusCode, body)
		}

		var result map[string]interface{}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			resp.Body.Close()
			return nil, err
		}
		resp.Body.Close()

		items, _ := result["items"].([]interface{})
		for _, item := range items {
			itemMap, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			name, _ := itemMap["name"].(string)
			if name != playlistName {
				continue
			}
			// /v1/me/playlists also returns playlists the user merely follows,
			// so match on owner too - otherwise someone else's playlist can be
			// adopted and then written to.
			owner, _ := itemMap["owner"].(map[string]interface{})
			ownerID, _ := owner["id"].(string)
			if ownerID != userID {
				continue
			}
			id, ok := itemMap["id"].(string)
			if !ok {
				continue
			}
			match := Playlist{ID: id, Name: name}
			if tracks, ok := itemMap["tracks"].(map[string]interface{}); ok {
				if total, ok := tracks["total"].(float64); ok {
					match.TrackCount = int(total)
				}
			}
			matches = append(matches, match)
		}

		// Check for next page
		if next, ok := result["next"].(string); ok && next != "" {
			apiURL = next
		} else {
			break
		}
	}

	return matches, nil
}

// createPlaylist creates a new Spotify playlist for the current user
func createPlaylist(ctx context.Context, accessToken, playlistName string) (*Playlist, error) {
	body := map[string]interface{}{
		"name":        playlistName,
		"description": "Auto-generated playlist for liked songs",
		"public":      false,
	}

	jsonBody, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	apiURL := "https://api.spotify.com/v1/me/playlists"
	req, err := http.NewRequestWithContext(ctx, "POST", apiURL, strings.NewReader(string(jsonBody)))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("playlist create failed with %d: %s", resp.StatusCode, errBody)
	}

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}

	id, ok := result["id"].(string)
	if !ok {
		return nil, fmt.Errorf("playlist create response had no id")
	}
	name, _ := result["name"].(string)

	return &Playlist{ID: id, Name: name}, nil
}

// getPlaylistTracks retrieves all tracks in a playlist
func getPlaylistTracks(ctx context.Context, accessToken, playlistID string) (map[string]bool, error) {
	trackSet := make(map[string]bool)
	apiURL := fmt.Sprintf("https://api.spotify.com/v1/playlists/%s/tracks?limit=100", playlistID)

	for apiURL != "" {
		req, err := http.NewRequestWithContext(ctx, "GET", apiURL, nil)
		if err != nil {
			return nil, err
		}

		req.Header.Set("Authorization", "Bearer "+accessToken)

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()

		var result map[string]interface{}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			return nil, err
		}

		items, ok := result["items"].([]interface{})
		if ok {
			for _, item := range items {
				itemMap := item.(map[string]interface{})
				if track, ok := itemMap["track"].(map[string]interface{}); ok {
					if id, ok := track["id"].(string); ok {
						trackSet[id] = true
					}
				}
			}
		}

		if next, ok := result["next"].(string); ok && next != "" {
			apiURL = next
		} else {
			apiURL = ""
		}
	}

	return trackSet, nil
}

// filterNewSongs returns songs not already in playlist
func filterNewSongs(likedSongs []Track, existingTracks map[string]bool) []Track {
	var newSongs []Track
	for _, song := range likedSongs {
		if !existingTracks[song.ID] {
			newSongs = append(newSongs, song)
		}
	}

	return newSongs
}

// addTracksToPlaylist adds tracks to a playlist (max 100 at a time)
func addTracksToPlaylist(ctx context.Context, accessToken, playlistID string, tracks []Track) error {
	// Spotify API allows max 100 tracks per request
	batchSize := 100

	for i := 0; i < len(tracks); i += batchSize {
		end := i + batchSize
		if end > len(tracks) {
			end = len(tracks)
		}

		batch := tracks[i:end]
		uris := make([]string, len(batch))
		for j, track := range batch {
			uris[j] = track.URI
		}

		body := map[string]interface{}{
			"uris": uris,
		}

		jsonBody, err := json.Marshal(body)
		if err != nil {
			return err
		}

		apiURL := fmt.Sprintf("https://api.spotify.com/v1/playlists/%s/tracks", playlistID)
		req, err := http.NewRequestWithContext(ctx, "POST", apiURL, strings.NewReader(string(jsonBody)))
		if err != nil {
			return err
		}

		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("Content-Type", "application/json")

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusCreated {
			body, _ := io.ReadAll(resp.Body)
			return fmt.Errorf("failed to add tracks: %s", body)
		}
	}

	return nil
}