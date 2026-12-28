-- 预算硬上限：悬挂预占回收
--
-- 进程崩溃、网络中断等情况下，预占了额度但从未结算。
-- 这些额度会被永久冻结，租户的可用预算被凭空占用。
-- 本脚本按截止时间扫描并归还。
--
-- KEYS:
--   [1] 预算桶 Hash
--   [2] 悬挂预占索引 ZSET
--   [3] 预占记录 key 前缀（不含桶标识部分）
--
-- ARGV:
--   [1] now         当前时间戳（秒），0 表示用 Redis 时钟
--   [2] limit       单次回收的最大条数
--   [3] resvPrefix  预占记录 key 前缀
--   [4] ttl         桶过期秒数
--   [5] bucketTag   桶标识，用于归属判定
--
-- 返回：
--   {code, reclaimedCount, refundTotal}
--
-- 设计要点：
--   1. 用 ZRANGEBYSCORE 按分数窗口取候选，
--      复杂度 O(log N + limit)，与库内总 key 数无关。
--      比 SCAN 全库扫描强得多。
--   2. 逐条读预占记录确认 state == 'reserved' 才归还，
--      防止与结算并发时重复归还。
--   3. 必须按桶标识过滤归属。索引是共享的，
--      不跳过会把别的桶的成员错配到本桶，
--      导致同一预占被回收两次 = 凭空造额度 = 超卖。

local bucketKey = KEYS[1]
local expiryKey = KEYS[2]
local resvPrefix = ARGV[3]

local nowArg  = tonumber(ARGV[1])
local limit   = tonumber(ARGV[2])
local ttl     = tonumber(ARGV[4])
local bucketTag = ARGV[5]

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
    if tag == bucketTag then
      local idemKey = string.sub(member, sep + 1)
      local resvKey = resvPrefix .. idemKey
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
      -- 无论记录状态如何，本桶的成员都应移出索引。
      redis.call('ZREM', expiryKey, member)
    end
    -- 归属其他桶的成员：不能 ZREM，
    -- 那条预占属于别的桶，由那个桶自己的回收任务处理。
  else
    -- 老格式（裸幂等键，无桶标识）无法判断归属，
    -- 保守跳过回收（宁可漏回收也不错回收），但仍移除索引成员防膨胀。
    redis.call('ZREM', expiryKey, member)
  end
end

return {0, reclaimed, refundTotal}
