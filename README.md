# Spotify Monthly Playlist Sync

Automatically sync your Spotify liked songs to monthly playlists (e.g., "October '25", "November '25").

## Features

- 🎵 Auto-creates monthly playlists with format "Month 'YY" (e.g., "February '26")
- ⚡ Runs every 15 minutes (configurable)
- 🔄 Only adds songs liked in the current month
- 🚫 Automatically de-duplicates - won't add songs already in the playlist
- 🔁 Remembers each month's playlist ID in Cloud Storage - won't create duplicates
- 📦 Serverless deployment on Google Cloud Platform
- 💰 Runs entirely within GCP free tier
- 🔒 Secure credential storage with Secret Manager

## How It Works

1. Cloud Scheduler triggers a Cloud Function every 15 minutes
2. Function fetches your liked songs from the current month
3. Looks up this month's playlist ID in a Cloud Storage object (`playlists/YYYY-MM`)
4. On a cache miss only, searches your library by name and adopts a match, or creates a
   playlist if there is none — then records the ID so later runs skip the search entirely
5. Compares liked songs with tracks already in the playlist
6. Adds only new songs that aren't already in the playlist (prevents duplicates)
7. Repeats automatically throughout the month, reusing the same playlist

Step 3 is what keeps the playlist stable. Re-deriving the playlist by name on every run is
what previously produced duplicates: a missing scope or a rate-limited API call made the
search come up empty, and the function created a fresh playlist. The stored ID removes that
whole class of failure. If Cloud Storage is unreachable, the run fails rather than falling
back to a search — the mapping is treated as the source of truth, not a cache.

The function never deletes or unfollows a playlist. It abandons a stored ID only when
Spotify returns a 404 confirming the playlist is gone; any other error leaves the mapping
alone. This matters if you download the monthly playlist for offline use — the function
will not silently start writing to a different one.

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
   - Set redirect URI to `http://127.0.0.1:8080/callback`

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

Edit `monthlyPlaylistName()` in `main.go`:

```go
// Current: "October '25"
return t.Format("January '06")

// Other options:
return t.Format("01/2006")             // "10/2025"
return t.Format("2006-01")             // "2025-10"
return "Liked - " + t.Format("Jan 06") // "Liked - Oct 25"
```

Changing the format mid-month only affects playlists the function has not already
recorded. Months already present in the state bucket keep using their stored playlist ID
regardless of what the name would now render as — the stored ID wins over the name.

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
- **Cloud Storage**: 50k reads + 5k writes/month free (we use ~2,880 reads and 1–2 writes)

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

Each month's playlist ID is recorded in a Cloud Storage object
(`gs://${PROJECT_ID}-spotify-sync/playlists/YYYY-MM`) and read back on every subsequent run,
so the function should never create a second playlist for a month it already knows about.

If duplicates still appear:

1. Check what the function is actually using:
   `gcloud storage cat gs://${PROJECT_ID}-spotify-sync/playlists/$(date -u +%Y-%m)`
2. If that object is missing, the function fell back to searching your library by name.
   That search needs the `playlist-read-private` scope — without it, private playlists are
   invisible and the search always comes up empty. Re-run `oauth_setup.go` granting all scopes.
3. Deploy with `--max-instances=1` and `--concurrency=1`. The design assumes serial execution.
4. Fastest fix for the current month: write the correct playlist ID to the state object
   yourself — see "Repairing the Playlist Mapping" in `DEPLOYMENT_GUIDE.md` (5.3).

**The function never deletes or unfollows a playlist.** Removing duplicates is always a manual
step in the Spotify client, so a playlist you downloaded for offline use can't disappear on you.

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
