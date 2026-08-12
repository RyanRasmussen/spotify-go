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
gcloud services enable storage.googleapis.com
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

### 2.4 Create the Playlist State Bucket

The function records which playlist belongs to which month in a Cloud Storage bucket,
one tiny text object per month. This is what stops it creating duplicate playlists:
after the first run of a month, it reads the ID back instead of re-deriving it by
searching your library.

```bash
PROJECT_ID=$(gcloud config get-value project)

gcloud storage buckets create gs://${PROJECT_ID}-spotify-sync \
  --location=us-central1 \
  --uniform-bucket-level-access
```

Grant the runtime service account access. It needs `objectAdmin` rather than
`objectCreator` because it deletes the mapping when Spotify confirms with a 404 that
a playlist is gone — that delete only ever targets the **state object**, never a
playlist:

```bash
gcloud storage buckets add-iam-policy-binding gs://${PROJECT_ID}-spotify-sync \
  --member="serviceAccount:${RUNTIME_SA}" \
  --role="roles/storage.objectAdmin"
```

Storage stays inside the free tier: roughly 2,880 reads and 1–2 writes per month
against free allowances of 50,000 and 5,000 respectively.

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
  --set-env-vars="PLAYLIST_STATE_BUCKET=${PROJECT_ID}-spotify-sync" \
  --timeout=60s \
  --memory=256MB \
  --max-instances=1 \
  --concurrency=1
```

`PLAYLIST_STATE_BUCKET` is optional — the function defaults to
`${GOOGLE_CLOUD_PROJECT}-spotify-sync`, which is the bucket created in step 2.4. Set it
explicitly if you named the bucket something else.

**Preventing duplicate playlists:** the primary mechanism is the state bucket — the
month's playlist ID is read from Cloud Storage rather than re-derived by searching your
library. `--max-instances=1` and `--concurrency=1` are still required: they make
execution serial, which the design assumes. Keep both flags. If you already deployed
without them, redeploy with the command above to apply them.

If the state bucket is unreachable, the function returns a 500 and creates nothing. That
is deliberate — falling back to a library search is what produced duplicates in the first
place, so a storage outage fails loudly instead of degrading quietly.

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

### 5.3 Repairing the Playlist Mapping

The month → playlist mapping is a plain text object: the first line is the playlist ID,
the second is the display name. Rewriting it by hand is the escape hatch for anything the
function gets wrong.

```bash
PROJECT_ID=$(gcloud config get-value project)

# See which playlist the function is currently writing to
gcloud storage cat gs://${PROJECT_ID}-spotify-sync/playlists/$(date -u +%Y-%m)

# List every month on record
gcloud storage ls gs://${PROJECT_ID}-spotify-sync/playlists/
```

To point a month at a different playlist, get its ID from the Spotify client
(right-click the playlist → Share → Copy link; the ID is the path segment after
`/playlist/`), then overwrite the object:

```bash
printf '3xY2kAbCdEf1234567890\nAugust '"'"'26\n' \
  | gcloud storage cp - gs://${PROJECT_ID}-spotify-sync/playlists/2026-08
```

**The function never deletes or unfollows a Spotify playlist.** Cleaning up duplicates is
always a manual step in the Spotify client. The only thing it deletes is the state object
itself, and only when Spotify returns a 404 confirming the playlist is gone. Every other
error — a 429, a 5xx, a network blip — fails the run and leaves the mapping untouched,
because silently repointing at a different playlist would break an offline download.

Seeding a month in advance is also legitimate: write the object before the first run of
the month and the function will adopt that playlist rather than creating one.

### 5.4 Cost Estimation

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

**Cloud Storage (playlist state):**
- ~2,880 reads/month (free tier: 50,000 Class B ops) and 1–2 writes/month (free tier: 5,000 Class A ops)
- A few dozen bytes stored per month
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
- Once a month's ID is recorded in the state bucket, the function reuses it and stops
  searching by name, so duplicates should not recur. Check what it is using:
  `gcloud storage cat gs://${PROJECT_ID}-spotify-sync/playlists/$(date -u +%Y-%m)`
- If that object is missing, the function falls back to a name search for that month.
  The usual reason a search fails to find your playlist is a missing
  `playlist-read-private` scope — private playlists are invisible without it. Re-run
  `oauth_setup.go`, grant **all** requested permissions, and update the refresh token secret.
- Seed the object by hand (see 5.3) to end the problem immediately for the current month.

**Function picked the wrong playlist / logs show "N playlists named ... are owned by"**
- This only happens on a cache miss when duplicates already exist. The function adopts the
  one with the most tracks and logs every candidate.
- Fix it by writing the ID you want to the state object (see 5.3). The next run uses it.

**"Failed to resolve playlist"**
- Check that your refresh token has `playlist-modify-private` and `playlist-modify-public` scopes
- Verify your Spotify account can create playlists (check account limits)
- If the message mentions the state bucket, confirm the bucket exists and the runtime
  service account has `roles/storage.objectAdmin` on it (step 2.4). The function fails
  rather than guessing when it cannot read the mapping.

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

# Delete the playlist state bucket (your playlists are not affected)
gcloud storage rm --recursive gs://$(gcloud config get-value project)-spotify-sync

# Delete project (if desired)
gcloud projects delete spotify-sync-PROJECT_ID
```

---

## Next Steps