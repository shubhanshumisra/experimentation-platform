# End-to-end checks against the deployed gateway. Prints PASS/FAIL per check
# and exits 1 if any check failed. Needs gateway/.keys.json from 3-setup-products.ps1.
. "$PSScriptRoot\common.ps1"
$ErrorActionPreference = 'Continue'

$hostName = Get-ApigeeHost
$base = "https://$hostName/v1/exp"
$tokenUrl = "https://$hostName/v1/oauth/token"
$keys = Get-Content $KeysFile -Raw | ConvertFrom-Json
$free = $keys.'dashboard-free'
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
  $as = $a.Body | ConvertFrom-Json
  if (-not $as.tracked) { continue }   # universal control: no exposure
  $variant = $as.arm
  $e = Invoke-Http POST "$base/exposure" @($K, $J) "{`"unit`":`"$u`",`"exp`":`"monthly_price`",`"variant`":`"$variant`"}"
  $m = Invoke-Http POST "$base/metric" @($K, $J) "{`"unit`":`"$u`",`"metric`":`"lessons`",`"value`":$($i % 4)}"
  if ($e.Code -ne 202 -or $m.Code -ne 202) { $okIngest = $false }
}
Check 'exposure + metric -> 202' $okIngest
Start-Sleep 2   # the backend's logger flushes in batches

$q = "$base/results/monthly_price?metric=lessons&smoke=$([guid]::NewGuid().ToString('N'))"
$r1 = Invoke-Http GET $q @($K)
$r2 = Invoke-Http GET $q @($K)
Check 'results -> 200 readout' ($r1.Code -eq 200 -and $r1.Body -match '"arms"') "$($r1.Code) $($r1.Body)"
Check 'second identical results call is a cache hit' ($r2.Headers['x-cache-hit'] -eq 'true') "x-cache-hit=$($r2.Headers['x-cache-hit'])"

# The config stream sends the current config at once, then stays open (curl stops it).
$cfgNow = Invoke-Http GET "$base/config" @($K)
$ver = try { ($cfgNow.Body | ConvertFrom-Json).version } catch { -1 }
$r = Invoke-Http GET "$base/config/stream" @($K) -Extra @('-N', '--max-time', '5')
$first = [regex]::Match([string]$r.Body, '(?m)^id: (\d+)\r?\nevent: config')
Check 'SSE config stream -> current config pushed at once' ($r.Code -eq 200 -and $r.Headers['content-type'] -like 'text/event-stream*' -and $first.Success -and [int64]$first.Groups[1].Value -eq $ver) "$($r.Code) $($r.Headers['content-type']) first=$($first.Groups[1].Value) version=$ver"

# ---- Admin API: RBAC through OAuth scopes ----------------------------------
# Each admin app asks for the scopes of its role (saved by 3-setup-products.ps1).
function Get-Token($app) {
  $t = Invoke-Http POST $tokenUrl @('Content-Type: application/x-www-form-urlencoded') "grant_type=client_credentials&scope=$([uri]::EscapeDataString($app.scope))" -Extra @('-u', "$($app.key):$($app.secret)")
  if ($t.Code -ne 200) { return $null }
  ($t.Body | ConvertFrom-Json).access_token
}
$viewer = $keys.'admin-viewer'; $editor = $keys.'admin-editor'; $lifecycle = $keys.'admin-lifecycle'
$vt = Get-Token $viewer; $et = Get-Token $editor; $lt = Get-Token $lifecycle
Check 'each admin app gets a token for its role' ($vt -and $et -and $lt)
function Admin([string]$Method, [string]$Path, $app, [string]$token, [string]$Body = $null, [string[]]$More = @()) {
  $h = @("x-api-key: $($app.key)", $J) + $More
  if ($token) { $h += "Authorization: Bearer $token" }
  Invoke-Http $Method "$base/admin/experiments$Path" $h $Body
}

$r = Admin GET '' $viewer $null
Check 'admin API without a token -> 401' ($r.Code -eq 401 -and (Is-JsonError $r)) "$($r.Code) $($r.Body)"
$r = Admin GET '' $viewer $vt
Check 'viewer lists experiments' ($r.Code -eq 200) "$($r.Code)"

$key = "smoke_$([guid]::NewGuid().ToString('N').Substring(0, 8))"
$spec = "{`"key`":`"$key`",`"layer`":`"onboarding`",`"arms`":4,`"serve`":{`"control`":`"old`",`"A`":`"new`",`"B`":`"old`",`"C`":`"old`"},`"reason`":`"smoke test`"}"
$r = Admin POST '' $viewer $vt $spec
Check 'viewer cannot register (403)' ($r.Code -eq 403) "$($r.Code) $($r.Body)"
$r = Admin POST '' $editor $et $spec
Check 'editor registers (201)' ($r.Code -eq 201) "$($r.Code) $($r.Body)"
$r = Admin POST "/$key/start" $editor $et '{"revision":1,"reason":"smoke"}'
Check 'editor cannot start (403: start needs lifecycle_admin)' ($r.Code -eq 403) "$($r.Code) $($r.Body)"
$r = Admin POST "/$key/start" $viewer $vt '{"revision":1,"reason":"smoke"}' @('X-Scopes: experiments.start')
Check 'a client-sent X-Scopes header grants nothing (403)' ($r.Code -eq 403) "$($r.Code) $($r.Body)"
$r = Admin POST "/$key/start" $lifecycle $lt '{"revision":1,"reason":"smoke"}'
Check 'lifecycle admin starts (200)' ($r.Code -eq 200) "$($r.Code) $($r.Body)"
$r = Admin POST "/$key/arms" $lifecycle $lt '{"revision":2,"reason":"ramp","arm":"B","behaviour":"new"}'
Check 'lifecycle admin ramps arm B (200)' ($r.Code -eq 200) "$($r.Code) $($r.Body)"
$r = Admin POST "/$key/kill" $lifecycle $lt '{"revision":2,"reason":"stale"}'
Check 'stale revision -> 409' ($r.Code -eq 409) "$($r.Code) $($r.Body)"
$r = Admin POST "/$key/kill" $lifecycle $lt '{"revision":3,"reason":"smoke done"}' @('Idempotency-Key: smoke-kill-' + $key)
$r2 = Admin POST "/$key/kill" $lifecycle $lt '{"revision":3,"reason":"smoke done"}' @('Idempotency-Key: smoke-kill-' + $key)
Check 'kill applied once on a double click' ($r.Code -eq 200 -and $r2.Code -eq 200 -and $r2.Body -match '"replayed":true') "$($r.Code) $($r2.Code) $($r2.Body)"
$r = Admin GET "/$key/history" $viewer $vt
$changes = try { @(($r.Body | ConvertFrom-Json).changes).Count } catch { 0 }
Check 'viewer reads a 4-change history' ($r.Code -eq 200 -and $changes -eq 4) "$($r.Code) changes=$changes"

$r = Invoke-Http GET "$base/nope" @($K)
Check 'unknown path -> 404 JSON' ($r.Code -eq 404 -and (Is-JsonError $r)) "$($r.Code) $($r.Body)"

$backend = (& $Gcloud run services describe $Service --region $Region --project $Project --format 'value(status.url)').Trim()
$r = Invoke-Http GET "$backend/assign?unit=u1"
Check 'Cloud Run is private (direct call -> 403)' ($r.Code -eq 403) "$($r.Code)"

if ($script:failed -gt 0) { Write-Host "$script:failed check(s) failed" -ForegroundColor Red; exit 1 }
Write-Host 'all checks passed' -ForegroundColor Green
