-- Atomic sliding-window rate limit.
-- KEYS[1]: limiter key
-- ARGV[1]: now_ms
-- ARGV[2]: window_ms
-- ARGV[3]: rpm
-- ARGV[4]: member (unique per attempt; supplied by Go)

local key = KEYS[1]
local now_ms = tonumber(ARGV[1])
local window_ms = tonumber(ARGV[2])
local rpm = tonumber(ARGV[3])
local member = ARGV[4]

redis.call('ZREMRANGEBYSCORE', key, 0, now_ms - window_ms)
local count = redis.call('ZCARD', key)
if count < rpm then
    redis.call('ZADD', key, now_ms, member)
    redis.call('PEXPIRE', key, window_ms)
    return 1
end
return 0
