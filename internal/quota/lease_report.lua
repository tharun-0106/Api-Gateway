-- Takes a lease's cumulative count and renews the lease.
--
-- ARGV 2..: lease ID, gateway, total, lease time (ms)
-- Returns {1, used + leased}, or {0, 0} if the gateway no longer has the lease

local id = ARGV[2]
if not settle(id, ARGV[3], tonumber(ARGV[4])) then
  return {0, 0}
end
local expires = now + tonumber(ARGV[5])
redis.call('HSET', prefix .. id, 'expires_at', string.format('%.0f', expires))
redis.call('ZADD', leasesKey, expires, id)
return {1, taken()}
