// Seconds until the quota window resets, for the Retry-After header.
// Quota sets ratelimit.<policy>.expiry.time (epoch ms) when it counts a request.
var expiry = Number(context.getVariable("ratelimit.Q-ProductQuota.expiry.time"));
var now = Number(context.getVariable("system.timestamp"));
var secs = 60;
if (expiry > 0 && now > 0) {
  secs = Math.max(1, Math.ceil((expiry - now) / 1000));
}
context.setVariable("quota.retry.after", String(secs));
