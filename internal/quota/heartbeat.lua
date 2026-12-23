-- Notes that a gateway is alive, and returns how many are.
--
-- KEYS: sorted set of gateways by the time their last heartbeat expires
-- ARGV: gateway, how long a heartbeat lasts (ms); 0 removes the gateway

local time = redis.call('TIME')
local now = tonumber(time[1]) * 1000 + math.floor(tonumber(time[2]) / 1000)
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
if ARGV[2] == '0' then
  redis.call('ZREM', KEYS[1], ARGV[1])
else
  redis.call('ZADD', KEYS[1], now + tonumber(ARGV[2]), ARGV[1])
end
return redis.call('ZCARD', KEYS[1])
