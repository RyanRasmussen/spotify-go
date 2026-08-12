# Spotify Playlist Sync - Deployment Guide

This guide will walk you through deploying your Spotify playlist synchronization service to Google Cloud Platform.

## Prerequisites

1. **Google Cloud Account** with billing enabled
2. **Spotify Developer Account** (free)
3. **gcloud CLI** installed ([installation guide](https://cloud.google.com/sdk/docs/install))
4. **Go 1.21+** installed locally

---

## Part 1: Spotify API Setup

### 1.1 Create Spotify Application

1. Go to [Spotify Developer Dashboard](https://developer.spotify.com/dashboard)
2. Click "Create app"
3. Fill in:
   - **App name**: "Playlist Sync"
   - **App description**: "Auto-sync liked songs to monthly playlists"
   - **Redirect URI**: `http://127.0.0.1:8080/callback`
   - **APIs used**: Web API
4. Click "Save"
5. Note your **Client ID** and **Client Secret** (click "Show client secret")

**Important:** The redirect URI must be exactly `http://127.0.0.1:8080/callback` (not `localhost`) to match the OAuth setup script.

### 1.2 Get Your Refresh Token

Run the OAuth helper locally to get your refresh token:

```bash
# Set environment variables
export SPOTIFY_CLIENT_ID="your_client_id_here"
export SPOTIFY_CLIENT_SECRET="your_client_secret_here"

# Run the OAuth setup script
go run oauth_setup.go
```

Follow the instructions:
1. Open the URL in your browser
2. Log in to Spotify and **authorize all requested permissions**
3. After authorization, you'll be redirected to a URL that won't load (that's OK!)
4. Copy the **entire URL** from your browser's address bar
5. Paste it into the terminal when prompted
6. Copy the **SPOTIFY_REFRESH_TOKEN** from the output

**Critical:** Make sure to grant **all** requested OAuth scopes when authorizing:
- `user-library-read` - Read your liked songs
- `playlist-read-private` - Read your private playlists (required to find existing monthly playlists)
- `playlist-modify-private` - Create and modify private playlists
- `playlist-modify-public` - Create and modify public playlists

Without `playlist-read-private`, the function will create duplicate playlists instead of reusing existing ones!

---

## Part 2: Google Cloud Setup

### 2.1 Initialize GCP Project

```bash
# Login to GCP
gcloud auth login

# Create a new project (or use existing)
gcloud projects create spotify-sync-PROJECT_ID --name="Spotify Sync"

# Set as default project
gcloud config set project spotify-sync-PROJECT_ID

# Enable required APIs
gcloud services enable cloudfunctions.googleapis.com
gcloud services enable cloudscheduler.googleapis.com
gcloud services enable secretmanager.googleapis.com
gcloud services enable cloudbuild.googleapis.com
```

### 2.2 Store Secrets in Secret Manager

```bash
# Store Client ID
echo -n "your_client_id_here" | gcloud secrets create spotify-client-id \
  --data-file=- \
  --replication-policy="automatic"

# Store Client Secret
echo -n "your_client_secret_here" | gcloud secrets create spotify-client-secret \
  --data-file=- \
  --replication-policy="automatic"

# Store Refresh Token
echo -n "your_refresh_token_here" | gcloud secrets create spotify-refresh-token \
  --data-file=- \
  --replication-policy="automatic"
```

### 2.3 Allow the Function to Persist Rotated Refresh Tokens

As of **July 20, 2026**, Spotify [rotates refresh tokens](https://developer.spotify.com/blog/2026-06-18-refresh-token-expiration):
a refresh may return a **new** `refresh_token` that must be saved, or the old one
stops working. The function writes the rotated token back as a new version of the
`spotify-refresh-token` secret, so its runtime service account needs write access
(the `--set-secrets` mount below only grants read).

```bash
# Gen2 functions run on Cloud Run using the Compute Engine default service account
PROJECT_NUMBER=$(gcloud projects describe $(gcloud config get-value project) --format='value(projectNumber)')
RUNTIME_SA="${PROJECT_NUMBER}-compute@developer.gserviceaccount.com"

# Allow adding new versions of the refresh-token secret
gcloud secrets add-iam-policy-binding spotify-refresh-token \
  --member="serviceAccount:${RUNTIME_SA}" \
  --role="roles/secretmanager.secretVersionAdder"
```

> If you deploy with a custom `--service-account`, grant the role to that account instead.

---

## Part 3: Deploy Cloud Function

### 3.1 Prepare Your Code

Your project structure should include:

```
spotify-playlist-sync/
├── main.go              # Main Cloud Function code
├── go.mod              # Go module dependencies
├── go.sum              # Go dependency checksums
└── .gcloudignore       # Files to exclude from deployment (optional)
```

Make sure your `go.mod` file has the correct module path. The `oauth_setup.go` file is only needed locally and won't be deployed.

### 3.2 Deploy the Function

```bash
# Navigate to your project directory
cd spotify-playlist-sync

# Deploy the Cloud Function
gcloud functions deploy spotify-playlist-sync \
  --gen2 \
  --runtime=go125 \
  --region=us-central1 \
  --source=. \
  --entry-point=SpotifyPlaylistSync \
  --trigger-http \
  --allow-unauthenticated \
  --set-secrets='SPOTIFY_CLIENT_ID=spotify-client-id:latest,SPOTIFY_CLIENT_SECRET=spotify-client-secret:latest,SPOTIFY_REFRESH_TOKEN=spotify-refresh-token:latest' \
  --timeout=60s \
  --memory=256MB \
  --max-instances=1 \
  --concurrency=1
```

**Preventing duplicate playlists:** `--max-instances=1` and `--concurrency=1` ensure only one invocation runs at a time. Without this, overlapping runs (e.g. scheduler + manual trigger) can each create a new playlist before any sees the other. If you already deployed without these flags, redeploy with the same command above (including the two new flags) to apply them.

**Note the function URL** from the output - you'll need it for the scheduler.

### 3.3 Test the Function

```bash
# Get the function URL
FUNCTION_URL=$(gcloud functions describe spotify-playlist-sync \
  --region=us-central1 \
  --gen2 \
  --format='value(serviceConfig.uri)')

# Test it manually
curl $FUNCTION_URL
```

You should see a response like:
- `"Successfully added X songs to playlist 'February '26'"` - New songs were added
- `"All liked songs already in playlist 'February '26'"` - All songs already in playlist
- `"No liked songs found for current month"` - No songs liked this month yet

**Note:** The playlist name format is "Month 'YY" (e.g., "February '26"). Playlists are created as **private** by default.

---

## Part 4: Setup Cloud Scheduler

### 4.1 Create a Scheduler Job

```bash
# Create job that runs every 15 minutes
gcloud scheduler jobs create http spotify-sync-scheduler \
  --location=us-central1 \
  --schedule="*/15 * * * *" \
  --uri=$FUNCTION_URL \
  --http-method=GET \
  --oidc-service-account-email=$(gcloud config get-value project)@appspot.gserviceaccount.com
```

### 4.2 Adjust Schedule (Optional)

To change the frequency, update the cron expression:

```bash
# Every 5 minutes
--schedule="*/5 * * * *"

# Every 30 minutes
--schedule="*/30 * * * *"

# Every hour
--schedule="0 * * * *"

# Update existing job
gcloud scheduler jobs update http spotify-sync-scheduler \
  --location=us-central1 \
  --schedule="*/30 * * * *"
```

### 4.3 Test the Scheduler

```bash
# Manually trigger the job
gcloud scheduler jobs run spotify-sync-scheduler \
  --location=us-central1
```

---

## Part 5: Monitoring & Maintenance

### 5.1 View Logs

```bash
# View function logs
gcloud functions logs read spotify-playlist-sync \
  --region=us-central1 \
  --gen2 \
  --limit=50

# Stream logs in real-time
gcloud functions logs read spotify-playlist-sync \
  --region=us-central1 \
  --gen2 \
  --follow
```

### 5.2 Check Scheduler Status

```bash
# List all jobs
gcloud scheduler jobs list --location=us-central1

# Describe specific job
gcloud scheduler jobs describe spotify-sync-scheduler \
  --location=us-central1
```

### 5.3 Cost Estimation

**Cloud Functions (Gen 2):**
- 15-min intervals = 96 invocations/day = ~2,880/month
- Free tier: 2 million invocations/month
- Cost: **FREE** (well within free tier)

**Cloud Scheduler:**
- 1 job
- Free tier: 3 jobs
- Cost: **FREE**

**Secret Manager:**
- 3 secrets
- Free tier: 6 secrets
- Cost: **FREE**

**Total monthly cost: $0** (within free tier limits)

---

## Troubleshooting

### Function Errors

```bash
# Check function details
gcloud functions describe spotify-playlist-sync \
  --region=us-central1 \
  --gen2

# View recent errors
gcloud functions logs read spotify-playlist-sync \
  --region=us-central1 \
  --gen2 \
  --limit=20 \
  --filter="severity=ERROR"
```

### Common Issues

**"Missing Spotify credentials"**
- Verify secrets are created: `gcloud secrets list`
- Check function has access to secrets

**"Failed to get access token"**
- If the error mentions **`invalid_grant`**, the refresh token expired or was revoked.
  Since July 20, 2026, Spotify refresh tokens expire ~6 months after the original
  authorization (refreshing does **not** reset the timer), so periodic re-auth is
  required. Re-run `oauth_setup.go` and store the new token:
  `echo -n "new_token" | gcloud secrets versions add spotify-refresh-token --data-file=-`
- Make sure you granted all OAuth scopes when authorizing
- Confirm the function can **write** rotated tokens (see step 2.3). If the logs show
  "Spotify rotated the refresh token but Secret Manager is unavailable", the
  `secretVersionAdder` role or `GOOGLE_CLOUD_PROJECT` is missing — grant/set it,
  then reseed the token once as above.

**"No liked songs found"**
- This is normal if you haven't liked any songs this month yet
- Like a song on Spotify and wait for next scheduler run

**Duplicate playlists being created**
- **Most common cause:** Missing `playlist-read-private` scope
- Solution: Re-run `oauth_setup.go` and make sure to grant **all** requested permissions
- Update the refresh token secret with the new token
- The function will now find and reuse existing monthly playlists instead of creating duplicates

**"Failed to get/create playlist"**
- Check that your refresh token has `playlist-modify-private` and `playlist-modify-public` scopes
- Verify your Spotify account can create playlists (check account limits)

---

## Updating the Function

To modify the code and redeploy:

```bash
# Make your changes to main.go

# Redeploy (use same runtime version as initial deployment)
gcloud functions deploy spotify-playlist-sync \
  --gen2 \
  --runtime=go125 \
  --region=us-central1 \
  --source=. \
  --entry-point=SpotifyPlaylistSync \
  --trigger-http \
  --allow-unauthenticated \
  --set-secrets='SPOTIFY_CLIENT_ID=spotify-client-id:latest,SPOTIFY_CLIENT_SECRET=spotify-client-secret:latest,SPOTIFY_REFRESH_TOKEN=spotify-refresh-token:latest' \
  --timeout=60s \
  --memory=256MB \
  --max-instances=1 \
  --concurrency=1
```

**Note:** The deployment process will automatically rebuild your function. You don't need to run `go build` or update `go.mod` manually - Cloud Functions handles this during deployment.

---

## Cleanup (If Needed)

```bash
# Delete scheduler job
gcloud scheduler jobs delete spotify-sync-scheduler --location=us-central1

# Delete function
gcloud functions delete spotify-playlist-sync --region=us-central1 --gen2

# Delete secrets
gcloud secrets delete spotify-client-id
gcloud secrets delete spotify-client-secret
gcloud secrets delete spotify-refresh-token

# Delete project (if desired)
gcloud projects delete spotify-sync-PROJECT_ID
```

---

## Next Steps