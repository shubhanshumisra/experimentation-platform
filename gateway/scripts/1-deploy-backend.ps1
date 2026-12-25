# Builds the Go service from source and deploys it to Cloud Run as a PRIVATE service:
# only the Apigee proxy's service account may invoke it.
. "$PSScriptRoot\common.ps1"
$repo = Split-Path -Parent $Root

Invoke-Gcloud config set project $Project
Invoke-Gcloud services enable run.googleapis.com cloudbuild.googleapis.com artifactregistry.googleapis.com iam.googleapis.com

# One instance: the demo keeps exposures and config in memory, so several
# instances would each hold a different slice of the data.
Invoke-Gcloud run deploy $Service --source $repo --region $Region `
  --no-allow-unauthenticated --max-instances 1 --min-instances 0 `
  --cpu 1 --memory 512Mi --timeout 3600 --concurrency 80 --quiet

# Service account the proxy uses to mint Google ID tokens for Cloud Run.
$sa = & $Gcloud iam service-accounts list --filter "email=$ProxySA" --format 'value(email)'
if (-not $sa) {
  Invoke-Gcloud iam service-accounts create apigee-proxy --display-name 'Apigee proxy -> Cloud Run'
}
Invoke-Gcloud run services add-iam-policy-binding $Service --region $Region `
  --member "serviceAccount:$ProxySA" --role roles/run.invoker --quiet

$url = (& $Gcloud run services describe $Service --region $Region --format 'value(status.url)').Trim()
Write-Host "Backend: $url (private; a direct call without a token gets 403)"
