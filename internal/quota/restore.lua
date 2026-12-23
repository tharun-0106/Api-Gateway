-- Makes sure Redis counts at least what the usage record holds, creating the
-- quota if it is missing. It only ever raises "used", so repeating it, or two
-- gateways running it at once, is safe.
--
-- A request is reserved or leased here before it is recorded in Postgres, so the
-- recorded total can never be more than what the customer really used. Requests
-- that were recorded but not reported yet are already inside "leased", so only
-- what neither count covers is added.
--
-- KEYS: quota hash
-- ARGV: recorded total, generation to use if new, when the key expires (Unix seconds)
-- Returns "leased". Unused quota in there may have hidden missing requests.

local quota = redis.call('HMGET', KEYS[1], 'used', 'leased')
local missing = tonumber(ARGV[1]) - tonumber(quota[1] or 0) - tonumber(quota[2] or 0)
if missing > 0 or not quota[1] then
  redis.call('HINCRBY', KEYS[1], 'used', math.max(0, missing))
end
if redis.call('HSETNX', KEYS[1], 'gen', ARGV[2]) == 1 then
  redis.call('EXPIREAT', KEYS[1], ARGV[3])
end
return tonumber(quota[2] or 0)
