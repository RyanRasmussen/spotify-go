// oauth_manual.go
// WSL-friendly version - no local server needed
// go run oauth_setup.go
//
// Excluded from the package build: this is a standalone `package main` helper
// living alongside `package spotifyplaylistsync`, which would otherwise break
// `go build ./...`. Naming the file explicitly on the command line bypasses the
// constraint, so `go run oauth_setup.go` still works.

//go:build ignore

package main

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
)

func main() {
	clientID := os.Getenv("SPOTIFY_CLIENT_ID")
	clientSecret := os.Getenv("SPOTIFY_CLIENT_SECRET")

	if clientID == "" || clientSecret == "" {
		log.Fatal("Please set SPOTIFY_CLIENT_ID and SPOTIFY_CLIENT_SECRET environment variables")
	}

	// Build authorization URL
	authURL := buildAuthURL(clientID)

	fmt.Println("\n=== Spotify OAuth Setup ===\n")
	fmt.Println("1. Open this URL in your browser:")
	fmt.Println(authURL)
	fmt.Println("\n2. After authorizing, you'll be redirected to a URL that looks like:")
	fmt.Println("   http://127.0.0.1:8080/callback?code=AQD...")
	fmt.Println("\n3. The page won't load (that's OK!)")
	fmt.Println("4. Copy the ENTIRE URL from your browser's address bar")
	fmt.Println("5. Paste it here and press Enter:\n")

	var redirectedURL string
	fmt.Print("Paste URL: ")
	fmt.Scanln(&redirectedURL)

	// Extract code from URL
	code := extractCode(redirectedURL)
	if code == "" {
		log.Fatal("Could not extract authorization code from URL")
	}

	fmt.Println("\n✓ Found authorization code!")
	fmt.Println("Exchanging for refresh token...\n")

	// Exchange code for tokens
	token, err := exchangeCodeForToken(context.Background(), clientID, clientSecret, code)
	if err != nil {
		log.Fatalf("Failed to exchange code for token: %v", err)
	}

	fmt.Println("=== ✅ SUCCESS! ===\n")
	fmt.Println("Save these credentials in GCP Secret Manager:\n")
	fmt.Printf("SPOTIFY_CLIENT_ID=%s\n", clientID)
	fmt.Printf("SPOTIFY_CLIENT_SECRET=%s\n", clientSecret)
	fmt.Printf("SPOTIFY_REFRESH_TOKEN=%s\n", token.RefreshToken)
	fmt.Println("\nYou can now deploy your Cloud Function!")
}

func buildAuthURL(clientID string) string {
	params := url.Values{}
	params.Set("client_id", clientID)
	params.Set("response_type", "code")
	params.Set("redirect_uri", "http://127.0.0.1:8080/callback")
	params.Set("scope", "user-library-read playlist-read-private playlist-modify-private playlist-modify-public")
	params.Set("show_dialog", "true")

	return "https://accounts.spotify.com/authorize?" + params.Encode()
}

func extractCode(redirectURL string) string {
	// Handle both full URL and just the query string
	if !strings.Contains(redirectURL, "?") {
		return ""
	}

	parts := strings.Split(redirectURL, "?")
	if len(parts) < 2 {
		return ""
	}

	params, err := url.ParseQuery(parts[1])
	if err != nil {
		return ""
	}

	return params.Get("code")
}

type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

func exchangeCodeForToken(ctx context.Context, clientID, clientSecret, code string) (*TokenResponse, error) {
	data := url.Values{}
	data.Set("grant_type", "authorization_code")
	data.Set("code", code)
	data.Set("redirect_uri", "http://127.0.0.1:8080/callback")

	req, err := http.NewRequestWithContext(ctx, "POST", "https://accounts.spotify.com/api/token", strings.NewReader(data.Encode()))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(clientID, clientSecret)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("token exchange failed (%d): %s", resp.StatusCode, body)
	}

	var token TokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&token); err != nil {
		return nil, err
	}

	return &token, nil
}