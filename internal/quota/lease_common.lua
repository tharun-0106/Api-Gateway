-- Shared by the lease scripts; Go puts this in front of each of them.
--
-- A customer's month holds used + leased <= limit. "leased" is what gateways hold
-- and have not reported yet. A lease key is made from its ID here rather than
-- passed in, which is fine with one Redis server; the hash tag in the prefix keeps
-- all of a customer's keys together.
--
-- KEYS: quota hash, sorted set of the month's leases by expiry
-- ARGV: lease key prefix, then what each script says

local quotaKey, leasesKey, prefix = KEYS[1], KEYS[2], ARGV[1]
local time = redis.call('TIME')
local now = tonumber(time[1]) * 1000 + math.floor(tonumber(time[2]) / 1000) -- milliseconds

-- What is no longer available this month.
local function taken()
  local q = redis.call('HMGET', quotaKey, 'used', 'leased')
  return tonumber(q[1] or 0) + tonumber(q[2] or 0)
end

-- Deletes a lease and gives back what it had not reported. Deleting in the same
-- script is what makes that happen only once. A lease from before the quota was
-- rebuilt has another generation, and is not part of "leased".
local function close(id, gen, unreported)
  redis.call('DEL', prefix .. id)
  redis.call('ZREM', leasesKey, id)
  if gen == redis.call('HGET', quotaKey, 'gen') then
    redis.call('HINCRBY', quotaKey, 'leased', -unreported)
  end
end

-- Closes every expired lease and returns how many there were.
local function reclaim()
  local ids = redis.call('ZRANGEBYSCORE', leasesKey, '-inf', now)
  for _, id in ipairs(ids) do
    local l = redis.call('HMGET', prefix .. id, 'gen', 'granted', 'reported')
    close(id, l[1], tonumber(l[2] or 0) - tonumber(l[3] or 0))
  end
  return #ids
end

-- Raises what the lease has reported to total, its cumulative count, so a report
-- that is repeated or arrives late changes nothing. Returns what is still
-- unreported and the generation, or nothing if the lease is unknown, expired,
-- replaced or held by another gateway.
local function settle(id, gateway, total)
  local l = redis.call('HMGET', prefix .. id, 'gateway', 'gen', 'granted', 'reported', 'expires_at')
  if l[1] ~= gateway or l[2] ~= redis.call('HGET', quotaKey, 'gen') or tonumber(l[5]) <= now then
    return nil
  end
  local granted, reported = tonumber(l[3]), tonumber(l[4])
  local increase = math.min(total, granted) - reported
  if increase > 0 then
    redis.call('HINCRBY', quotaKey, 'used', increase)
    redis.call('HINCRBY', quotaKey, 'leased', -increase)
    reported = redis.call('HINCRBY', prefix .. id, 'reported', increase)
  end
  return granted - reported, l[2]
end

