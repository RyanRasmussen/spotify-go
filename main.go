package spotifyplaylistsync

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/compute/metadata"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	secretmanagerpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/GoogleCloudPlatform/functions-framework-go/functions"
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
}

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

	// Get or create monthly playlist
	playlistName := getCurrentMonthlyPlaylistName()
	playlist, err := getOrCreatePlaylist(ctx, accessToken, userID, playlistName)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to get/create playlist: %v", err), http.StatusInternalServerError)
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

// getCurrentMonthPlaylistName generates playlist name ex. October '25
func getCurrentMonthlyPlaylistName() string {
	now := time.Now()
	return now.Format("January '06")
}

// getOrCreatePlaylist finds existing monthly playlist or creates a new one
func getOrCreatePlaylist(ctx context.Context, accessToken, userID, playlistName string) (*Playlist, error) {
	// Search for existing playlist that matches this month's name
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

		items, ok := result["items"].([]interface{})
		if ok {
			for _, item := range items {
				itemMap := item.(map[string]interface{})
				name, _ := itemMap["name"].(string)
				if name == playlistName {
					return &Playlist{
						ID:   itemMap["id"].(string),
						Name: name,
					}, nil
				}
			}
		}

		// Check for next page
		if next, ok := result["next"].(string); ok && next != "" {
			apiURL = next
		} else {
			break
		}
	}

	// Create new playlist if none matched
	return createPlaylist(ctx, accessToken, playlistName)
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

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}

	return &Playlist{
		ID:   result["id"].(string),
		Name: result["name"].(string),
	}, nil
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