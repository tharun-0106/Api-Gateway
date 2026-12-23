-- Makes sure Redis counts at least what the usage record holds, creating the
-- quota if it is missing. It only ever raises "used", so repeating it, or two
-- gateways running it at once, is safe.
--
-- A request is reserved here before it is recorded in Postgres, so the recorded
-- total can never be more than what the customer really used.
--
-- KEYS: quota hash
-- ARGV: recorded total, generation to use if new, when the key expires (Unix seconds)

local used = redis.call('HGET', KEYS[1], 'used')
if not used or tonumber(used) < tonumber(ARGV[1]) then
  redis.call('HSET', KEYS[1], 'used', ARGV[1])
end
if redis.call('HSETNX', KEYS[1], 'gen', ARGV[2]) == 1 then
  redis.call('EXPIREAT', KEYS[1], ARGV[3])
end
return redis.call('HGET', KEYS[1], 'used')
