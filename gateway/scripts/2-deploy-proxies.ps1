# Bundles the two proxies, imports them as new revisions and deploys them to $ApigeeEnv.
# The Cloud Run URL is written into the target endpoints at bundle time.
. "$PSScriptRoot\common.ps1"

$backend = (& $Gcloud run services describe $Service --region $Region --project $Project --format 'value(status.url)').Trim()
if (-not $backend) { throw "Cloud Run service $Service not found: run 1-deploy-backend.ps1 first" }

# The deploying user must be allowed to act as the proxy's service account.
$me = (& $Gcloud config get-value account).Trim()
Invoke-Gcloud iam service-accounts add-iam-policy-binding $ProxySA --project $Project `
  --member "user:$me" --role roles/iam.serviceAccountUser --quiet | Out-Null

$build = Join-Path $env:TEMP "exp-gateway-build"
foreach ($name in 'experimentation-oauth', 'experimentation-v1') {
  $dir = Join-Path $build $name
  if (Test-Path $dir) { Remove-Item -Recurse -Force $dir }
  New-Item -ItemType Directory -Force $dir | Out-Null
  Copy-Item -Recurse (Join-Path $Root "apigee\proxies\$name\apiproxy") $dir
  Get-ChildItem (Join-Path $dir 'apiproxy\targets') -Filter *.xml -ErrorAction SilentlyContinue | ForEach-Object {
    $xml = (Get-Content $_.FullName -Raw).Replace('__BACKEND_URL__', $backend)
    [IO.File]::WriteAllText($_.FullName, $xml)   # UTF-8 without BOM
  }
  $zip = Join-Path $build "$name.zip"
  if (Test-Path $zip) { Remove-Item $zip }
  # tar.exe (bsdtar) writes forward-slash paths, which Apigee needs; Compress-Archive in PS 5.1 does not.
  & tar.exe -a -c -f $zip -C $dir apiproxy
  if ($LASTEXITCODE -ne 0) { throw "zip of $name failed" }

  $import = curl.exe -sS -f -X POST "$ApigeeApi/apis?name=$name&action=import" `
    -H "Authorization: Bearer $(Get-Token)" -F "file=@$zip" | ConvertFrom-Json
  if (-not $import.revision) { throw "import of $name failed" }
  $rev = $import.revision
  Write-Host "$name imported as revision $rev"

  $q = "override=true"
  if ($name -eq 'experimentation-v1') { $q += "&serviceAccount=$ProxySA" }
  Invoke-Apigee POST "/environments/$ApigeeEnv/apis/$name/revisions/$rev/deployments?$q" | Out-Null

  $deadline = (Get-Date).AddMinutes(5)
  do {
    Start-Sleep 5
    $d = Invoke-Apigee GET "/environments/$ApigeeEnv/apis/$name/revisions/$rev/deployments"
    Write-Host "  $name r$rev : $($d.state)"
  } while ($d.state -ne 'READY' -and (Get-Date) -lt $deadline)
  if ($d.state -ne 'READY') { throw "$name r$rev not READY: $($d | ConvertTo-Json -Depth 5)" }
}
Write-Host "Gateway: https://$(Get-ApigeeHost)/v1/exp"
