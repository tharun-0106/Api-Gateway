-- Takes a lease's final count and gives back the rest.
--
-- ARGV 2..: lease ID, gateway, total
-- Returns {1, used + leased}, or {0, 0} if the gateway no longer has the lease

local unreported, gen = settle(ARGV[2], ARGV[3], tonumber(ARGV[4]))
if not unreported then
  return {0, 0}
end
close(ARGV[2], gen, unreported)
return {1, taken()}
