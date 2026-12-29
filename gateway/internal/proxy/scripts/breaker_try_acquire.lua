-- 熔断器：尝试占用半开探测名额（跨副本共享状态）
--
-- KEYS[1] 熔断状态 hash 的 key
-- ARGV[1] 上游名（作为 hash 字段前缀）
-- ARGV[2] 冷却时长（毫秒）
-- ARGV[3] 半开期最大探测数
-- ARGV[4] 当前时间（毫秒）
-- ARGV[5] 状态 TTL（秒）
--
-- 返回：1 = 放行，0 = 拒绝
--
-- 为什么必须用 Lua 原子执行：
--
--   多副本下「读状态 → 判断 → 改状态」若分三步，
--   两个副本会同时认为自己抢到了半开名额，
--   冷却刚结束就把全量探测请求一起打向还没恢复的上游——
--   熔断器反而成了压垮上游的帮凶。
--
-- 状态字段（每个上游一组，以「上游名:」为前缀）：
--   <upstream>:state      0=closed 1=open 2=half_open
--   <upstream>:failures   连续失败计数
--   <upstream>:opened_at  熔断打开时刻（毫秒）
--   <upstream>:probes     半开期已放行的探测数

local prefix = ARGV[1] .. ':'
local cooldown = tonumber(ARGV[2])
local max_probes = tonumber(ARGV[3])
local now = tonumber(ARGV[4])
local ttl = tonumber(ARGV[5])

local state = tonumber(redis.call('HGET', KEYS[1], prefix .. 'state') or '0')
local opened_at = tonumber(redis.call('HGET', KEYS[1], prefix .. 'opened_at') or '0')
local probes = tonumber(redis.call('HGET', KEYS[1], prefix .. 'probes') or '0')

local allowed = 0

if state == 0 then
  -- closed：正常放行。
  allowed = 1
elseif state == 1 then
  -- open：冷却未结束则拒绝，冷却结束转入半开并占用首个探测名额。
  if now - opened_at >= cooldown then
    redis.call('HSET', KEYS[1], prefix .. 'state', 2, prefix .. 'probes', 1)
    allowed = 1
  end
else
  -- half_open：探测名额未满才放行，不给正在恢复的上游加压。
  if probes < max_probes then
    redis.call('HINCRBY', KEYS[1], prefix .. 'probes', 1)
    allowed = 1
  end
end

-- 刷新 TTL，防止上游下线后状态残留。
redis.call('EXPIRE', KEYS[1], ttl)

return allowed
