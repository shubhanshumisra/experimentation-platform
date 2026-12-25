# Offers more load than each product allows and records what the gateway does
# with it. Results go to results/gateway/*.json.
#   1. free app, 20 req/s for 20 s on /assign  -> spike arrest (5 req/s) turns the excess into 429
#   2. pro app, 20 req/s for 20 s on /assign   -> within 50 req/s, nearly all 200
#   3. free app, 2 req/s for 40 s on /assign   -> under the spike rate, but 80 > 60/min quota -> 429 near the end
. "$PSScriptRoot\common.ps1"
$repo = Split-Path -Parent $Root
$keys = Get-Content $KeysFile -Raw | ConvertFrom-Json
$base = "https://$(Get-ApigeeHost)/v1/exp"
$outDir = Join-Path $repo 'results\gateway'
New-Item -ItemType Directory -Force $outDir | Out-Null

$exe = Join-Path $env:TEMP 'gwload.exe'
Push-Location $repo; go build -o $exe ./cmd/gwload; $ok = $LASTEXITCODE -eq 0; Pop-Location
if (-not $ok) { throw 'go build failed' }

Write-Host '== free app over the spike rate'; & $exe -url "$base/assign?unit=load-1" -key $keys.'dashboard-free'.key -rps 20 -duration 20s -out (Join-Path $outDir 'free_spike.json')
Write-Host 'waiting 65 s for the minute quota to reset'; Start-Sleep 65
Write-Host '== pro app at the same rate'; & $exe -url "$base/assign?unit=load-2" -key $keys.'service-pro'.key -rps 20 -duration 20s -out (Join-Path $outDir 'pro_spike.json')
Write-Host 'waiting 65 s for the minute quota to reset'; Start-Sleep 65
Write-Host '== free app past its minute quota'; & $exe -url "$base/assign?unit=load-3" -key $keys.'dashboard-free'.key -rps 2 -duration 40s -out (Join-Path $outDir 'free_quota.json')
