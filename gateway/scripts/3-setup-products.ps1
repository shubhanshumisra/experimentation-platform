# Creates two API products (free, pro), one developer and two apps, and saves
# the apps' keys and secrets to gateway/.keys.json (git-ignored).
#   exp-free : 60 requests/min, 5 req/s spike rate, no config publishing
#   exp-pro  : 600 requests/min, 50 req/s spike rate, OAuth scope config.write
. "$PSScriptRoot\common.ps1"

$products = @(
  @{ name = 'exp-free'; quota = '60';  spike = '5ps';  scopes = @() },
  @{ name = 'exp-pro';  quota = '600'; spike = '50ps'; scopes = @('config.write') }
)
foreach ($p in $products) {
  $body = @{
    name = $p.name; displayName = $p.name; approvalType = 'auto'
    environments = @($ApigeeEnv)
    proxies = @('experimentation-v1', 'experimentation-oauth')
    quota = $p.quota; quotaInterval = '1'; quotaTimeUnit = 'minute'
    scopes = $p.scopes
    attributes = @(@{ name = 'access'; value = 'public' }, @{ name = 'spike_rate'; value = $p.spike })
  }
  if (Invoke-Apigee GET "/apiproducts/$($p.name)" -AllowMissing) {
    Invoke-Apigee PUT "/apiproducts/$($p.name)" $body | Out-Null; Write-Host "updated product $($p.name)"
  } else {
    Invoke-Apigee POST '/apiproducts' $body | Out-Null; Write-Host "created product $($p.name)"
  }
}

$dev = 'demo-developer@example.com'
if (-not (Invoke-Apigee GET "/developers/$dev" -AllowMissing)) {
  Invoke-Apigee POST '/developers' @{ email = $dev; firstName = 'Demo'; lastName = 'Developer'; userName = 'demo-developer' } | Out-Null
  Write-Host "created developer $dev"
}

$keys = @{}
foreach ($app in @(@{ name = 'dashboard-free'; product = 'exp-free' }, @{ name = 'admin-pro'; product = 'exp-pro' })) {
  $a = Invoke-Apigee GET "/developers/$dev/apps/$($app.name)" -AllowMissing
  if (-not $a) {
    $a = Invoke-Apigee POST "/developers/$dev/apps" @{ name = $app.name; apiProducts = @($app.product) }
    Write-Host "created app $($app.name)"
  }
  $c = $a.credentials[0]
  $keys[$app.name] = @{ key = $c.consumerKey; secret = $c.consumerSecret; product = $app.product }
}
$keys | ConvertTo-Json | Set-Content -Encoding utf8 $KeysFile
Write-Host "keys saved to $KeysFile (do not commit)"
