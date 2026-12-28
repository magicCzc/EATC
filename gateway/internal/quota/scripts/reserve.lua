-- 预算硬上限：原子预占
--
-- 在请求发往上游之前冻结额度，是 PRD「预算硬上限必须在请求路径中
-- 做可靠的额度预留或原子检查」的实现基础。
--
-- KEYS:
--   [1] 预算桶 Hash          —— 字段：used（已占用）、limit（上限）
--   [2] 预占记录 Hash        —— 字段：cost / actual / state / deadline / created
--   [3] 悬挂预占索引 ZSET    —— member = <桶标识>|<幂等键>，score = deadline
--
-- ARGV:
--   [1] cost         预占额度（加权 Token 数），必须 > 0
--   [2] limit        预算上限，<= 0 表示不限额
--   [3] idempotencyKey 幂等键（consumer + attempt_id）
--   [4] ttl          预占记录过期秒数
--   [5] deadline     预占截止时间戳（秒），0 表示由 Redis 按 ttl 推算
--   [6] bucketTag    桶标识，用于索引成员与回收归属判定
--
-- 返回：
--   {code, available, retryAfter}
--     code=0 预占成功
--     code=1 额度不足（available=剩余额度，retryAfter=建议等待毫秒）
--     code=2 幂等命中（返回首次预占结果，不重复扣减）
--     code=3 参数非法
--
-- 设计要点：
--   1. 幂等检查必须前置于额度检查。
--      网关重试会用同一 attempt_id 重复调用，若先判额度，
--      第二次会因「额度已被自己冻住」而被误判超限，重试永远失败。
--   2. 时间一律取 Redis 权威时钟（redis.call('TIME')）。
--      多网关实例的客户端时钟会漂移，各自算出的截止时间不一致，
--      会导致预占记录提前过期或永不释放。
--   3. 不做速率补充。这是「预算硬上限」而非速率限制：
--      预算是周期性的总量约束，桶内 used 只增不减，
--      到周期边界由外部（控制面）显式重置或滚动。
--
-- IMPORTANT: 本脚本不做任何额度估算，只按调用方给的 cost 精确扣减。

local bucketKey    = KEYS[1]
local resvKey     = KEYS[2]
local expiryKey   = KEYS[3]

local cost        = tonumber(ARGV[1])
local limit       = tonumber(ARGV[2])
local idemKey     = ARGV[3]
local ttl         = tonumber(ARGV[4])
local deadlineArg = tonumber(ARGV[5])
local bucketTag   = ARGV[6]

if cost == nil or cost <= 0 or idemKey == '' or ttl == nil or ttl <= 0 then
  return {3, 0, 0}
end

-- 幂等检查：命中已存在的预占记录时直接返回首次结果。
local existing = redis.call('HMGET', resvKey, 'cost', 'state')
local prevCost = tonumber(existing[1])
local prevState = existing[2]

if prevCost ~= nil and prevState == 'reserved' then
  -- 同一幂等键的重复预占：额度已冻结过，不再重复扣减。
  local used = tonumber(redis.call('HGET', bucketKey, 'used') or '0')
  local avail = limit > 0 and math.max(limit - used, 0) or -1
  return {2, avail, 0}
end

-- 读取当前已占用额度。
local used = tonumber(redis.call('HGET', bucketKey, 'used') or '0')

-- 额度检查：limit <= 0 表示该维度不限额。
if limit > 0 and used + cost > limit then
  local avail = math.max(limit - used, 0)
  -- 建议等待：按当前预算消耗速率估算。
  -- 说明：预算场景下没有稳定速率可参考，给一个保守提示值即可，
  -- 真实重试时机由调用方按重试策略决定。
  local retryAfter = 1000
  return {1, avail, retryAfter}
end

-- Redis 权威时钟。
local t = redis.call('TIME')
local now = tonumber(t[1])
local deadline = deadlineArg
if deadline == nil or deadline <= 0 then
  deadline = now + ttl
end

-- 预占：冻结额度。
redis.call('HSET', bucketKey, 'used', used + cost)
redis.call('EXPIRE', bucketKey, ttl * 4)

-- 记录预占状态。
redis.call('HSET', resvKey,
  'cost', cost,
  'state', 'reserved',
  'deadline', deadline,
  'created', now,
  'bucket', bucketTag)
-- IMPORTANT: 记录 TTL 必须大于 deadline 的剩余时间，
-- 否则回收任务只能看到孤立的索引成员，额度会永久泄漏。
redis.call('EXPIRE', resvKey, ttl + 300)

-- 悬挂索引：带桶标识，防止同一幂等键在多个桶间互相覆盖。
redis.call('ZADD', expiryKey, deadline, bucketTag .. '|' .. idemKey)

return {0, limit > 0 and math.max(limit - used - cost, 0) or -1, 0}
