-- 预算硬上限：命名空间级悬挂预占回收
--
-- 进程崩溃、网络中断等情况下，预占了额度但从未结算。
-- 这些额度会被永久冻结，租户的可用预算被凭空占用。
-- 本脚本按截止时间扫描整个命名空间的悬挂索引并归还。
--
-- 与 reclaim.lua 的关系：
--   reclaim.lua      单桶回收，需要调用方逐桶触发，
--                    且必须传对 bucketKey 与 bucketTag，否则会错归还。
--   reclaim_ns.lua   命名空间级回收，一次覆盖该租户的全部桶。
--
-- 为什么可以跨桶：
--   索引成员格式是 <桶标识>|<幂等键>，其中桶标识是
--   escapeSegment(主体|模型|类别)，而桶 key 的后缀同样是
--   escapeSegment(主体|模型|类别)——两者字面相同。
--   因此从成员里切出桶标识后，可以直接拼出桶 key，
--   无需调用方预先知道有哪些桶。
--
-- KEYS:
--   [1] 悬挂预占索引 ZSET
--   [2] 桶 key 前缀（含桶标识之前的部分，形如 <prefix>:{<ns>}:bucket:）
--
-- ARGV:
--   [1] now         当前时间戳（秒），0 表示用 Redis 时钟
--   [2] limit       单次回收的最大条数
--   [3] resvPrefix  预占记录 key 前缀（含桶标识，形如 <prefix>:{<ns>}:resv:<tag>:）
--   [4] ttl         桶过期秒数
--
-- 返回：
--   {code, reclaimedCount, refundTotal}
--
-- 设计要点：
--   1. 用 ZRANGEBYSCORE 按分数窗口取候选，
--      复杂度 O(log N + limit)，与库内总 key 数无关。
--   2. 逐条读预占记录确认 state == 'reserved' 才归还，
--      防止与结算并发时重复归还。
--   3. 归还的桶 key 由成员里的桶标识现场拼出，
--      因此同一命名空间下不同桶的成员不会串位——
--      这正是「同一预占被归还两次 = 凭空造额度 = 超卖」的防线。
--   4. 记录已不处于 reserved 状态（已结算/已释放）的成员，
--      同样要从索引移除，否则索引会随请求量单调膨胀。

local expiryKey = KEYS[1]
local bucketPrefix = KEYS[2]

local nowArg = tonumber(ARGV[1])
local limit  = tonumber(ARGV[2])
local resvPrefix = ARGV[3]
local ttl    = tonumber(ARGV[4])

if limit == nil or limit <= 0 then
  limit = 100
end

local now = nowArg
if now == nil or now <= 0 then
  local t = redis.call('TIME')
  now = tonumber(t[1])
end

local candidates = redis.call('ZRANGEBYSCORE', expiryKey, '-inf', now, 'LIMIT', 0, limit)

local reclaimed = 0
local refundTotal = 0

for _, member in ipairs(candidates) do
  -- 索引成员格式：<桶标识>|<幂等键>
  local sep = string.find(member, '|', 1, true)
  if sep ~= nil then
    local tag = string.sub(member, 1, sep - 1)
    local idemKey = string.sub(member, sep + 1)

    -- 桶标识与桶 key 后缀是同一个转义形式，可直接拼接。
    local bucketKey = bucketPrefix .. tag
    -- 预占记录 key 的前缀已含桶标识，追加幂等键即得完整 key。
    local resvKey = resvPrefix .. tag .. ':' .. idemKey

    local rec = redis.call('HMGET', resvKey, 'cost', 'state')
    local reserved = tonumber(rec[1])
    local state = rec[2]
    if reserved ~= nil and state == 'reserved' then
      local used = tonumber(redis.call('HGET', bucketKey, 'used') or '0')
      local newUsed = used - reserved
      if newUsed < 0 then
        newUsed = 0
      end
      redis.call('HSET', bucketKey, 'used', newUsed)
      if ttl ~= nil and ttl > 0 then
        redis.call('EXPIRE', bucketKey, ttl * 4)
      end
      redis.call('HSET', resvKey, 'state', 'reclaimed')
      redis.call('EXPIRE', resvKey, ttl + 300)
      reclaimed = reclaimed + 1
      refundTotal = refundTotal + reserved
    end
    -- 无论记录状态如何，成员都应移出索引。
    redis.call('ZREM', expiryKey, member)
  else
    -- 老格式（裸幂等键，无桶标识）无法判断归属，
    -- 保守跳过回收（宁可漏回收也不错回收），但仍移除索引成员防膨胀。
    redis.call('ZREM', expiryKey, member)
  end
end

return {0, reclaimed, refundTotal}
