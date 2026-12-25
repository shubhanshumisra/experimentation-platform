# Creates the API products, one developer and its apps, and saves the apps'
# keys and secrets to gateway/.keys.json (git-ignored).
#
# Data plane (assign, exposure, metric, results, GET config):
#   exp-free : 60 requests/min, 5 req/s spike rate
#   exp-pro  : 600 requests/min, 50 req/s spike rate
#
# Admin API roles (RBAC). Each role is a product whose OAuth scopes match
# internal/auth.Roles; an admin-panel client is an app subscribed to one of
# them, and gets a token with those scopes from /v1/oauth/token.
#   exp-admin-viewer    : experiments.read
#   exp-admin-editor    : + experiments.write (register, edit while ready, cancel)
#   exp-admin-lifecycle : + experiments.start, .arms, .scale, .kill
. "$PSScriptRoot\common.ps1"

$read = 'experiments.read'
$editor = @($read, 'experiments.write')
$lifecycle = $editor + @('experiments.start', 'experiments.arms', 'experiments.scale', 'experiments.kill')
$products = @(
  @{ name = 'exp-free';            quota = '60';  spike = '5ps';  scopes = @() },
  @{ name = 'exp-pro';             quota = '600'; spike = '50ps'; scopes = @() },
  @{ name = 'exp-admin-viewer';    quota = '120'; spike = '10ps'; scopes = @($read) },
  @{ name = 'exp-admin-editor';    quota = '120'; spike = '10ps'; scopes = $editor },
  @{ name = 'exp-admin-lifecycle'; quota = '120'; spike = '10ps'; scopes = $lifecycle }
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

$apps = @(
  @{ name = 'dashboard-free';  product = 'exp-free';            scopes = @() },
  @{ name = 'service-pro';     product = 'exp-pro';             scopes = @() },
  @{ name = 'admin-viewer';    product = 'exp-admin-viewer';    scopes = @($read) },
  @{ name = 'admin-editor';    product = 'exp-admin-editor';    scopes = $editor },
  @{ name = 'admin-lifecycle'; product = 'exp-admin-lifecycle'; scopes = $lifecycle }
)
$keys = @{}
foreach ($app in $apps) {
  $a = Invoke-Apigee GET "/developers/$dev/apps/$($app.name)" -AllowMissing
  if (-not $a) {
    $a = Invoke-Apigee POST "/developers/$dev/apps" @{ name = $app.name; apiProducts = @($app.product) }
    Write-Host "created app $($app.name)"
  }
  $c = $a.credentials[0]
  # scope: what the app asks for in its token request (space-separated).
  $keys[$app.name] = @{ key = $c.consumerKey; secret = $c.consumerSecret; product = $app.product; scope = ($app.scopes -join ' ') }
}
$keys | ConvertTo-Json | Set-Content -Encoding utf8 $KeysFile
Write-Host "keys saved to $KeysFile (do not commit)"
