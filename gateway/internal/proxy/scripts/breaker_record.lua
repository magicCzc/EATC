-- 熔断器：记录本次调用结果（跨副本共享状态）
--
-- KEYS[1] 熔断状态 hash 的 key
-- ARGV[1] 上游名（作为 hash 字段前缀）
-- ARGV[2] 是否失败（1=失败，0=成功）
-- ARGV[3] 失败阈值
-- ARGV[4] 当前时间（毫秒）
-- ARGV[5] 状态 TTL（秒）
--
-- 返回：1 = 本次调用让熔断首次打开，0 = 未打开
--
-- 为什么必须用 Lua 原子执行：
--
--   多副本下「读失败计数 → 加一 → 判断阈值 → 写回」若分多步，
--   多个副本的并发失败会互相覆盖，
--   实际阈值会被放大成「副本数 × 配置阈值」——
--   熔断器看起来在工作，但永远比预期晚很多才触发。
--
-- 状态跃迁规则与本地熔断器完全一致：
--   half_open + 失败 → 回到 open 并重置冷却计时
--   half_open + 成功 → 回到 closed，失败计数清零
--   open + 失败      → 刷新失败计数但不刷新 opened_at
--                      （否则「跳过」被当成失败会不断重置冷却，
--                        熔断器在持续流量下永远打不开）
--   closed + 失败    → 计数加一，达到阈值则打开

local prefix = ARGV[1] .. ':'
local failed = tonumber(ARGV[2])
local threshold = tonumber(ARGV[3])
local now = tonumber(ARGV[4])
local ttl = tonumber(ARGV[5])

local state = tonumber(redis.call('HGET', KEYS[1], prefix .. 'state') or '0')
local failures = tonumber(redis.call('HGET', KEYS[1], prefix .. 'failures') or '0')

local opened = 0

if state == 2 then
  -- half_open：探测结果决定熔断器的去留。
  if failed == 1 then
    redis.call('HSET', KEYS[1],
      prefix .. 'state', 1,
      prefix .. 'opened_at', now,
      prefix .. 'probes', 0,
      prefix .. 'failures', threshold)
    opened = 1
  else
    redis.call('HSET', KEYS[1],
      prefix .. 'state', 0,
      prefix .. 'failures', 0,
      prefix .. 'probes', 0)
  end
elseif state == 1 then
  -- open：熔断期间不应有真实请求通过，保守刷新计数但不重置冷却。
  if failed == 1 then
    redis.call('HSET', KEYS[1], prefix .. 'failures', threshold)
  end
else
  -- closed：成功即清零连续失败计数。
  if failed == 0 then
    redis.call('HSET', KEYS[1], prefix .. 'failures', 0)
  else
    failures = redis.call('HINCRBY', KEYS[1], prefix .. 'failures', 1)
    if failures >= threshold then
      redis.call('HSET', KEYS[1],
        prefix .. 'state', 1,
        prefix .. 'opened_at', now,
        prefix .. 'probes', 0)
      opened = 1
    end
  end
end

redis.call('EXPIRE', KEYS[1], ttl)

return opened
