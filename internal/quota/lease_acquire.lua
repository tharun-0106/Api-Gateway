-- Grants a new lease on part of the month's quota.
--
-- ARGV 2..: lease ID, gateway, period, its start and end (Unix seconds), monthly
--           limit, batch size, lease time (ms), when the keys expire (Unix seconds)
-- Returns {status, now (ms), granted, used + leased, leased, leases reclaimed}

local id, gateway, period = ARGV[2], ARGV[3], ARGV[4]
if now < tonumber(ARGV[5]) * 1000 or now >= tonumber(ARGV[6]) * 1000 then
  return {'period', now, 0, 0, 0, 0} -- the caller has the wrong month
end
local gen = redis.call('HGET', quotaKey, 'gen')
if not gen then
  return {'missing', now, 0, 0, 0, 0}
end

local reclaimed = reclaim()
local available = tonumber(ARGV[7]) - taken()
if available <= 0 then
  return {'quota', now, 0, taken(), tonumber(redis.call('HGET', quotaKey, 'leased') or 0), reclaimed}
end

-- Batches shrink near the limit, so one gateway does not hold all that is left.
local granted = math.max(1, math.min(tonumber(ARGV[8]), math.floor(available / 4)))
local expires = now + tonumber(ARGV[9])
redis.call('HSET', prefix .. id, 'gateway', gateway, 'period', period, 'gen', gen,
  'granted', granted, 'reported', 0, 'expires_at', string.format('%.0f', expires))
redis.call('EXPIREAT', prefix .. id, ARGV[10])
redis.call('ZADD', leasesKey, expires, id)
redis.call('EXPIREAT', leasesKey, ARGV[10])
redis.call('HSET', quotaKey, 'limit', ARGV[7])
local leased = redis.call('HINCRBY', quotaKey, 'leased', granted)
return {'ok', now, granted, taken(), leased, reclaimed}
