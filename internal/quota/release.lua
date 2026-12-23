-- Gives back one reserved request that was never sent.
--
-- The generation is new each time the quota is created. If Redis lost its data
-- since the reservation, the rebuilt total does not include that request, and
-- giving it back would hand out one extra.
--
-- KEYS: quota hash
-- ARGV: generation from the reservation

if redis.call('HGET', KEYS[1], 'gen') ~= ARGV[1] then
  return 0
end
redis.call('HINCRBY', KEYS[1], 'used', -1)
return 1
