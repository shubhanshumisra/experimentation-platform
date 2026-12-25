# End-to-end checks against the deployed gateway. Prints PASS/FAIL per check
# and exits 1 if any check failed. Needs gateway/.keys.json from 3-setup-products.ps1.
. "$PSScriptRoot\common.ps1"
$ErrorActionPreference = 'Continue'

$hostName = Get-ApigeeHost
$base = "https://$hostName/v1/exp"
$tokenUrl = "https://$hostName/v1/oauth/token"
$keys = Get-Content $KeysFile -Raw | ConvertFrom-Json
$free = $keys.'dashboard-free'
$pro = $keys.'admin-pro'
$tmp = Join-Path $env:TEMP 'exp-smoke'
New-Item -ItemType Directory -Force $tmp | Out-Null
$script:failed = 0

# Runs curl.exe; returns status code, headers (lower-case names) and body.
function Invoke-Http([string]$Method, [string]$Url, [string[]]$Headers = @(), [string]$Body = $null, [string[]]$Extra = @()) {
  $bodyFile = Join-Path $tmp 'body'; $hdrFile = Join-Path $tmp 'headers'
  $a = @('-s', '-X', $Method, $Url, '-o', $bodyFile, '-D', $hdrFile, '-w', '%{http_code}') + $Extra
  foreach ($h in $Headers) { $a += @('-H', $h) }
  if ($Body) { $inFile = Join-Path $tmp 'in'; [IO.File]::WriteAllText($inFile, $Body); $a += @('--data-binary', "@$inFile") }
  $code = [int](& curl.exe @a)
  $hdr = @{}
  foreach ($line in (Get-Content $hdrFile -ErrorAction SilentlyContinue)) {
    if ($line -match '^([^:]+):\s*(.*)$') { $hdr[$Matches[1].ToLower()] = $Matches[2] }
  }
  [pscustomobject]@{ Code = $code; Headers = $hdr; Body = (Get-Content $bodyFile -Raw -ErrorAction SilentlyContinue) }
}

function Check([string]$Name, [bool]$Ok, [string]$Detail = '') {
  if ($Ok) { Write-Host "PASS  $Name" -ForegroundColor Green }
  else { Write-Host "FAIL  $Name  $Detail" -ForegroundColor Red; $script:failed++ }
}

function Is-JsonError($r) { try { [bool](($r.Body | ConvertFrom-Json).error) } catch { $false } }

$K = "x-api-key: $($free.key)"
$J = 'Content-Type: application/json'

$r = Invoke-Http GET "$base/healthz"
Check 'healthz needs no key' ($r.Code -eq 200) "$($r.Code)"

$r = Invoke-Http GET "$base/assign?unit=u1"
Check 'missing key -> 401 JSON' ($r.Code -eq 401 -and (Is-JsonError $r)) "$($r.Code) $($r.Body)"

$r = Invoke-Http GET "$base/assign?unit=u1" @('x-api-key: not-a-key')
Check 'bad key -> 401' ($r.Code -eq 401) "$($r.Code)"

$r = Invoke-Http GET "$base/assign?unit=u1" @($K)
Check 'assign with key -> 200' ($r.Code -eq 200 -and $r.Body -match '"configVersion"') "$($r.Code) $($r.Body)"

$r = Invoke-Http GET "$base/assign" @($K)
Check 'backend validation passes through (no unit -> 400)' ($r.Code -eq 400 -and (Is-JsonError $r)) "$($r.Code)"

# Exposures and metrics for a few users so the readout has data.
$okIngest = $true
foreach ($i in 1..12) {
  $u = "smoke-$i"
  $a = (Invoke-Http GET "$base/assign?unit=$u&exp=monthly_price" @($K))
  if ($a.Code -ne 200) { continue }
  $variant = ($a.Body | ConvertFrom-Json).variant
  $e = Invoke-Http POST "$base/exposure" @($K, $J) "{`"unit`":`"$u`",`"exp`":`"monthly_price`",`"variant`":`"$variant`"}"
  $m = Invoke-Http POST "$base/metric" @($K, $J) "{`"unit`":`"$u`",`"metric`":`"lessons`",`"value`":$($i % 4)}"
  if ($e.Code -ne 202 -or $m.Code -ne 202) { $okIngest = $false }
}
Check 'exposure + metric -> 202' $okIngest
Start-Sleep 2   # the backend's logger flushes in batches

$q = "$base/results/monthly_price?metric=lessons&smoke=$([guid]::NewGuid().ToString('N'))"
$r1 = Invoke-Http GET $q @($K)
$r2 = Invoke-Http GET $q @($K)
Check 'results -> 200 readout' ($r1.Code -eq 200 -and $r1.Body -match '"srm"') "$($r1.Code) $($r1.Body)"
Check 'second identical results call is a cache hit' ($r2.Headers['x-cache-hit'] -eq 'true') "x-cache-hit=$($r2.Headers['x-cache-hit'])"

$r = Invoke-Http GET "$base/results/monthly_price/stream?metric=lessons&interval=300ms&max=3" @($K) -Extra @('-N', '--max-time', '20')
$events = ([regex]::Matches([string]$r.Body, '(?m)^event: readout')).Count
Check 'SSE stream -> 3 readout events' ($r.Code -eq 200 -and $r.Headers['content-type'] -like 'text/event-stream*' -and $events -eq 3) "$($r.Code) $($r.Headers['content-type']) events=$events"

$cfg = (Invoke-Http GET "$base/config" @($K)).Body
$cfgObj = $cfg | ConvertFrom-Json
$cfgObj.version = 0
$cfgJson = $cfgObj | ConvertTo-Json -Depth 10

$r = Invoke-Http PUT "$base/config" @($K, $J) $cfgJson
Check 'PUT /config without token -> 401' ($r.Code -eq 401) "$($r.Code)"

# The free product has no config.write scope: either no token is issued or the PUT is refused.
$t = Invoke-Http POST $tokenUrl @('Content-Type: application/x-www-form-urlencoded') 'grant_type=client_credentials&scope=config.write' -Extra @('-u', "$($free.key):$($free.secret)")
if ($t.Code -eq 200) {
  $ft = ($t.Body | ConvertFrom-Json).access_token
  $r = Invoke-Http PUT "$base/config" @($K, $J, "Authorization: Bearer $ft") $cfgJson
  Check 'free app token cannot publish config (403)' ($r.Code -eq 403) "$($r.Code) $($r.Body)"
} else {
  Check 'free app cannot get a config.write token' ($t.Code -in 400, 401) "$($t.Code) $($t.Body)"
}

$t = Invoke-Http POST $tokenUrl @('Content-Type: application/x-www-form-urlencoded') 'grant_type=client_credentials&scope=config.write' -Extra @('-u', "$($pro.key):$($pro.secret)")
Check 'pro app gets a token' ($t.Code -eq 200) "$($t.Code) $($t.Body)"
if ($t.Code -eq 200) {
  $pt = ($t.Body | ConvertFrom-Json).access_token
  $r = Invoke-Http PUT "$base/config" @("x-api-key: $($pro.key)", $J, "Authorization: Bearer $pt") $cfgJson
  $newVersion = try { ($r.Body | ConvertFrom-Json).version } catch { -1 }
  Check 'pro token publishes a new config version' ($r.Code -eq 200 -and $newVersion -gt 0) "$($r.Code) $($r.Body)"
}

$r = Invoke-Http GET "$base/nope" @($K)
Check 'unknown path -> 404 JSON' ($r.Code -eq 404 -and (Is-JsonError $r)) "$($r.Code) $($r.Body)"

$backend = (& $Gcloud run services describe $Service --region $Region --project $Project --format 'value(status.url)').Trim()
$r = Invoke-Http GET "$backend/assign?unit=u1"
Check 'Cloud Run is private (direct call -> 403)' ($r.Code -eq 403) "$($r.Code)"

if ($script:failed -gt 0) { Write-Host "$script:failed check(s) failed" -ForegroundColor Red; exit 1 }
Write-Host 'all checks passed' -ForegroundColor Green
