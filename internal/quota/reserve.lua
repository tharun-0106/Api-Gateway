-- Takes one request from a customer's month and minute, or neither.
--
-- KEYS: quota hash, rate limit string
-- ARGV: start and end of the period (Unix seconds), monthly limit, per-minute limit
-- Returns {status, now (Unix seconds), remaining this month, generation, wait (microseconds)}

local time = redis.call('TIME')
local seconds = tonumber(time[1])
if seconds < tonumber(ARGV[1]) or seconds >= tonumber(ARGV[2]) then
  return {'period', seconds, 0, '', 0} -- the caller has the wrong month
end

local quota = redis.call('HMGET', KEYS[1], 'used', 'gen')
if not quota[1] then
  return {'missing', seconds, 0, '', 0}
end
local limit = tonumber(ARGV[3])
local remaining = math.max(0, limit - tonumber(quota[1]))
if remaining == 0 then
  return {'quota', seconds, 0, '', 0}
end

-- The token bucket is stored as one number: when it will be full again. It
-- holds one minute of tokens, so taking one moves that time one interval later,
-- and the bucket is empty when it is a whole minute away. No key means full.
local minute = 60000000
local now = seconds * 1000000 + tonumber(time[2])
local interval = math.max(1, math.floor(minute / tonumber(ARGV[4])))
local full = tonumber(redis.call('GET', KEYS[2]) or 0)
-- Never above a minute, in case the server's clock was set back.
full = math.min(math.max(full, now), now + minute) + interval
if full > now + minute then
  return {'rate', seconds, remaining, '', full - now - minute}
end

-- %.0f, because Lua's own conversion keeps only 14 digits and microseconds need 16.
redis.call('SET', KEYS[2], string.format('%.0f', full), 'PX', string.format('%.0f', math.ceil((full - now) / 1000)))
redis.call('HINCRBY', KEYS[1], 'used', 1)
redis.call('HSET', KEYS[1], 'limit', ARGV[3])
return {'ok', seconds, remaining - 1, quota[2], 0}
