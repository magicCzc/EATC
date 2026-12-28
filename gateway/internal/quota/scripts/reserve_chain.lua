-- 预算硬上限：链路原子预占（四层聚合预算）
--
-- 一次请求可能同时受企业、部门、项目、应用多层预算约束。
-- 本脚本在同一租户命名空间（同一 Redis hash tag，天然同 slot）
-- 下一次性检查并冻结组织链上所有命中预算的桶：
--   - 任一桶额度不足 → 整个预占失败（预算硬上限不被穿透）；
--   - 全部桶可用 → 全部桶一起扣减（Lua 原子性，不存在中间态）。
--
-- 这就是 PRD 缺口 #10「四层聚合预算」的执行基础：
-- 叶子的生效上限 = 链路 min（任一桶耗尽即整体拒绝），
-- 因此无需在控制面显式计算 min(parent, child)。
--
-- KEYS:
--   [1]          悬挂预占索引 ZSET（租户级共享）
--   [2..N+1]     第 i 个预算桶 Hash        —— 字段：used
--   [N+2..2N+1]  第 i 个预占记录 Hash      —— 字段：cost/state/deadline/created/bucket
--
-- ARGV:
--   [1]           cost          预占额度（加权 Token 数），必须 > 0
--   [2]           idemKey       幂等键（consumer + attempt_id，已转义）
--   [3]           ttl           预占记录过期秒数
--   [4]           N             桶数量
--   [5..4+N]      第 i 个桶的 limit（<= 0 表示该桶不限额）
--   [5+N..4+2N]   第 i 个桶的 bucketTag（已转义的桶维度标识）
--
-- 返回：
--   {code, available, retryAfter}
--     code=0 预占成功（available=链路上最紧的剩余额度，-1 表示全部不限额）
--     code=1 额度不足（available=剩余最少的桶余额，retryAfter=建议等待毫秒）
--     code=2 幂等命中（返回首次预占结果，不重复扣减）
--     code=3 参数非法
--     code=4 桶列表为空（链路预占至少需要一个桶）
--
-- 设计要点（与 reserve.lua 一致）：
--   1. 幂等检查必须前置于额度检查，重试才不会被自己冻住的额度误伤。
--   2. 时间一律取 Redis 权威时钟。
--   3. 记录 TTL 必须大于 deadline 剩余时间，否则回收任务看不到完整记录。
--   4. 索引成员 = <桶标识>|<幂等键>，带桶标识防跨桶覆盖与回收错配。

local expiryKey = KEYS[1]

local cost      = tonumber(ARGV[1])
local idemKey   = ARGV[2]
local ttl       = tonumber(ARGV[3])
local n         = tonumber(ARGV[4])

if cost == nil or cost <= 0 or idemKey == '' or ttl == nil or ttl <= 0 then
  return {3, 0, 0}
end
if n == nil or n <= 0 then
  return {4, 0, 0}
end

-- 幂等检查前置：任一桶已有 reserved 记录即命中。
for i = 1, n do
  local resvKey = KEYS[1 + n + i]
  local existing = redis.call('HMGET', resvKey, 'cost', 'state')
  local prevCost = tonumber(existing[1])
  local prevState = existing[2]
  if prevCost ~= nil and prevState == 'reserved' then
    -- 与 reserve.lua 相同：额度已冻结过，不重复扣减。
    -- available 用链上最紧的剩余额度回答，口径与正常路径一致。
    local minAvail = -1
    for j = 1, n do
      local limit = tonumber(ARGV[4 + j])
      if limit > 0 then
        local used = tonumber(redis.call('HGET', KEYS[1 + j], 'used') or '0')
        local avail = math.max(limit - used, 0)
        if minAvail == -1 or avail < minAvail then
          minAvail = avail
        end
      end
    end
    return {2, minAvail, 0}
  end
end

-- 额度检查：逐桶确认 used + cost <= limit。
-- 先全部检查再扣减，避免「扣了一半才发现超限」的中间态。
local minAvail = -1
for i = 1, n do
  local bucketKey = KEYS[1 + i]
  local limit = tonumber(ARGV[4 + i])
  if limit > 0 then
    local used = tonumber(redis.call('HGET', bucketKey, 'used') or '0')
    local avail = math.max(limit - used, 0)
    if minAvail == -1 or avail < minAvail then
      minAvail = avail
    end
    if used + cost > limit then
      -- 保守提示值，与 reserve.lua 一致。
      return {1, avail, 1000}
    end
  end
end

-- Redis 权威时钟。
local t = redis.call('TIME')
local now = tonumber(t[1])
local deadline = now + ttl

-- 全部检查通过：一次性冻结所有桶。
for i = 1, n do
  local bucketKey = KEYS[1 + i]
  local resvKey = KEYS[1 + n + i]
  local limit = tonumber(ARGV[4 + i])
  local bucketTag = ARGV[4 + n + i]

  if limit > 0 then
    local used = tonumber(redis.call('HGET', bucketKey, 'used') or '0')
    redis.call('HSET', bucketKey, 'used', used + cost)
    redis.call('EXPIRE', bucketKey, ttl * 4)
  end
  -- limit <= 0 的桶不扣 used，但仍建预占记录：
  -- 结算/释放靠记录状态机工作，缺记录会让链路结算失败。

  redis.call('HSET', resvKey,
    'cost', cost,
    'state', 'reserved',
    'deadline', deadline,
    'created', now,
    'bucket', bucketTag)
  redis.call('EXPIRE', resvKey, ttl + 300)

  redis.call('ZADD', expiryKey, deadline, bucketTag .. '|' .. idemKey)
end

-- 扣减后的剩余额度 = 扣减前余额 - cost（与 reserve.lua 的口径一致）。
return {0, minAvail > -1 and math.max(minAvail - cost, 0) or -1, 0}
