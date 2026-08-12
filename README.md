# Spotify Monthly Playlist Sync

Automatically sync your Spotify liked songs to monthly playlists (e.g., "October '25", "November '25").

## Features

- 🎵 Auto-creates monthly playlists with format "Month 'YY" (e.g., "February '26")
- ⚡ Runs every 15 minutes (configurable)
- 🔄 Only adds songs liked in the current month
- 🚫 Automatically de-duplicates - won't add songs already in the playlist
- 🔁 Reuses existing monthly playlists - won't create duplicates
- 📦 Serverless deployment on Google Cloud Platform
- 💰 Runs entirely within GCP free tier
- 🔒 Secure credential storage with Secret Manager

## How It Works

1. Cloud Scheduler triggers a Cloud Function every 15 minutes
2. Function fetches your liked songs from the current month
3. Searches for existing monthly playlist (e.g., "February '26") or creates a new one if it doesn't exist
4. Compares liked songs with tracks already in the playlist
5. Adds only new songs that aren't already in the playlist (prevents duplicates)
6. Repeats automatically throughout the month, reusing the same playlist

## Quick Start

### Prerequisites

- Google Cloud account with billing enabled
- Spotify account
- gcloud CLI installed
- Go 1.21+ installed

### Setup (10 minutes)

1. **Clone or create project directory**

```bash
mkdir spotify-playlist-sync
cd spotify-playlist-sync
```

2. **Copy the code files**

   - `main.go` - Main Cloud Function code
   - `go.mod` - Go dependencies
   - `oauth_setup.go` - One-time OAuth helper

3. **Get Spotify credentials**

   - Create app at [Spotify Developer Dashboard](https://developer.spotify.com/dashboard)
   - Note your Client ID and Client Secret
   - Set redirect URI to `http://localhost:8080/callback`

4. **Run OAuth setup**

```bash
export SPOTIFY_CLIENT_ID="your_client_id"
export SPOTIFY_CLIENT_SECRET="your_client_secret"
go run oauth_setup.go
```

   **Important:** The OAuth setup requests these scopes:
   - `user-library-read` - Read your liked songs
   - `playlist-read-private` - Read your private playlists (required to find existing monthly playlists)
   - `playlist-modify-private` - Create and modify private playlists
   - `playlist-modify-public` - Create and modify public playlists

   Make sure to grant all requested permissions when authorizing.

5. **Deploy to GCP**

Follow the complete deployment guide in `DEPLOYMENT_GUIDE.md`

## Configuration

### Change Sync Frequency

Edit the Cloud Scheduler cron expression:

```bash
# Every 5 minutes
gcloud scheduler jobs update http spotify-sync-scheduler \
  --location=us-central1 \
  --schedule="*/5 * * * *"

# Every 30 minutes
--schedule="*/30 * * * *"

# Every hour
--schedule="0 * * * *"
```

### Change Playlist Name Format

Edit `getCurrentMonthlyPlaylistName()` in `main.go`:

```go
// Current: "October '25"
return now.Format("January '06")

// Other options:
return now.Format("01/2006")             // "10/2025"
return now.Format("2006-01")             // "2025-10"
return "Liked - " + now.Format("Jan 06") // "Liked - Oct 25"
```

### Playlist Privacy

By default, monthly playlists are created as **private** (`public: false`). To make them public, edit the `createPlaylist()` function in `main.go` and change `"public": false` to `"public": true`.

## Project Structure

```
spotify-playlist-sync/
├── main.go              # Main Cloud Function (handles sync logic)
├── go.mod              # Go dependencies
├── go.sum              # Go dependency checksums
├── oauth_setup.go      # OAuth helper (run locally once to get refresh token)
├── README.md           # This file
├── DEPLOYMENT_GUIDE.md # Detailed setup instructions
└── .gcloudignore       # Files to exclude from deployment
```

## Monitoring

### View Logs

```bash
gcloud functions logs read spotify-playlist-sync \
  --region=us-central1 \
  --gen2 \
  --limit=50
```

### Manual Trigger

```bash
gcloud scheduler jobs run spotify-sync-scheduler \
  --location=us-central1
```

### Check Status

```bash
gcloud functions describe spotify-playlist-sync \
  --region=us-central1 \
  --gen2
```

## Cost

This project runs **completely free** within GCP's free tier:

- **Cloud Functions**: 2M invocations/month free (we use ~2,880)
- **Cloud Scheduler**: 3 jobs free (we use 1)
- **Secret Manager**: 6 secrets free (we use 3)

**Total monthly cost: $0**

## Troubleshooting

### "Missing Spotify credentials"

```bash
# Verify secrets exist
gcloud secrets list

# Recreate if needed
echo -n "your_token" | gcloud secrets create spotify-refresh-token --data-file=-
```

### "Failed to get access token"

Refresh token expired or invalid. Re-run `oauth_setup.go` to get a new one. Make sure to grant all requested OAuth scopes, especially `playlist-read-private` which is required to find existing monthly playlists.

Since **July 20, 2026**, Spotify [expires and rotates refresh tokens](https://developer.spotify.com/blog/2026-06-18-refresh-token-expiration): a refresh may return a new `refresh_token` (the function now saves it back to Secret Manager automatically), and tokens fully expire ~6 months after the original authorization. An `invalid_grant` error means you must re-authenticate with `oauth_setup.go` and add the new value as a version of the `spotify-refresh-token` secret. This requires the function's service account to have the `secretmanager.secretVersionAdder` role — see `DEPLOYMENT_GUIDE.md` step 2.3.

### Duplicate playlists being created

If the function keeps creating new playlists instead of reusing existing ones, check that:
1. Your refresh token has the `playlist-read-private` scope
2. The playlist name format matches exactly (check for typos or formatting differences)
3. The playlists are owned by the same Spotify account that authorized the app
4. Deploy with `--max-instances=1` and `--concurrency=1` so overlapping runs (e.g. scheduler + manual trigger) can't each create a new playlist

### Function not running

```bash
# Check scheduler status
gcloud scheduler jobs describe spotify-sync-scheduler --location=us-central1

# View recent errors
gcloud functions logs read spotify-playlist-sync \
  --region=us-central1 \
  --gen2 \
  --filter="severity=ERROR"
```

## Limitations

- Only syncs songs liked in the current month
- Runs on a schedule (not instant) - default is every 15 minutes
- Single user only (for now)
- Requires manual OAuth setup with proper scopes
- Playlists are created as private by default

## Future Enhancements

- [ ] Multi-user support with web frontend
- [ ] Custom playlist naming patterns
- [ ] Filter by genre or mood
- [ ] Backfill previous months
- [ ] Webhook support (when Spotify adds it)
- [ ] Email notifications for monthly summaries

## Contributing

Feel free to fork and customize for your needs! Some ideas:

- Add genre filtering using audio features API
- Create weekly instead of monthly playlists
- Sort songs by energy, tempo, or other attributes
- Add playlist cover art generation

## License

MIT License - feel free to use and modify as needed.

## Resources

- [Spotify Web API Docs](https://developer.spotify.com/documentation/web-api)
- [GCP Cloud Functions](https://cloud.google.com/functions/docs)
- [Go Documentation](https://go.dev/doc/)
- [Deployment Guide](./DEPLOYMENT_GUIDE.md)

---

**Made with ❤️ and Go**
