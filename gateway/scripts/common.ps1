# Shared settings and helpers, dot-sourced by the other scripts.
# Override any setting with an environment variable before running, e.g. $env:EXP_REGION = 'asia-south1'.
$ErrorActionPreference = 'Stop'

function Get-Setting($name, $default) { $v = [Environment]::GetEnvironmentVariable($name); if ($v) { $v } else { $default } }

$Project   = Get-Setting 'EXP_PROJECT' 'apigee-gateway-demo'
$Region    = Get-Setting 'EXP_REGION'  'us-central1'
$Org       = Get-Setting 'EXP_ORG'     $Project          # eval orgs are named after the project
$ApigeeEnv = Get-Setting 'EXP_ENV'     'eval'
$Service   = Get-Setting 'EXP_SERVICE' 'experimentation-api'
$ProxySA   = "apigee-proxy@$Project.iam.gserviceaccount.com"
$Root      = Split-Path -Parent $PSScriptRoot             # gateway/
$KeysFile  = Join-Path $Root '.keys.json'                 # git-ignored: app keys and secrets

$gcloudCmd = Get-Command gcloud -ErrorAction SilentlyContinue
$Gcloud = if ($gcloudCmd) { $gcloudCmd.Source } else { Join-Path $env:LOCALAPPDATA 'Google\Cloud SDK\google-cloud-sdk\bin\gcloud.cmd' }

function Invoke-Gcloud { & $Gcloud @args; if ($LASTEXITCODE -ne 0) { throw "gcloud $($args -join ' ') failed ($LASTEXITCODE)" } }

$ApigeeApi = "https://apigee.googleapis.com/v1/organizations/$Org"

function Get-Token { (& $Gcloud auth print-access-token).Trim() }

# Calls the Apigee management API. Returns the parsed JSON, or $null on 404 when -AllowMissing.
function Invoke-Apigee([string]$Method, [string]$Path, $Body = $null, [switch]$AllowMissing) {
  $h = @{ Authorization = "Bearer $(Get-Token)" }
  $p = @{ Method = $Method; Uri = "$ApigeeApi$Path"; Headers = $h }
  if ($null -ne $Body) { $p.Body = ($Body | ConvertTo-Json -Depth 10); $p.ContentType = 'application/json' }
  try { Invoke-RestMethod @p }
  catch {
    $code = $_.Exception.Response.StatusCode.value__
    if ($AllowMissing -and $code -eq 404) { return $null }
    throw "Apigee $Method $Path -> $code $($_.ErrorDetails.Message)"
  }
}

# Hostname of the environment group that serves $ApigeeEnv.
function Get-ApigeeHost {
  $override = Get-Setting 'EXP_HOST' ''
  if ($override) { return $override }
  $groups = Invoke-Apigee GET '/envgroups'
  foreach ($g in $groups.environmentGroups) {
    $att = Invoke-Apigee GET "/envgroups/$($g.name)/attachments"
    if ($att.environmentGroupAttachments.environment -contains $ApigeeEnv) { return $g.hostnames[0] }
  }
  throw "no environment group serves environment '$ApigeeEnv'"
}
