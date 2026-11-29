package repository

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// This script changes only ordinary-usage windows. Image money never enters
// Redis; unchanged windows preserve every concurrent ordinary increment.
const syncUserPlatformQuotaWindowsScript = `
local current=tonumber(redis.call('HGET',KEYS[1],'window_version') or '0')
if current>tonumber(ARGV[1]) then return redis.error_reply('quota window changed') end
local allocation=redis.call('HGET',KEYS[1],'quota_id')
local replaced=allocation and allocation~='0' and allocation~=ARGV[18]
local names={'daily','weekly','monthly'}
for i,name in ipairs(names) do
    local pos=3+(i-1)*4
    local old=redis.call('HGET',KEYS[1],name..'_window_start')
    local revision=redis.call('HGET',KEYS[1],name..'_window_revision')
    if replaced or old~=ARGV[pos] or (current>0 and revision~=ARGV[pos+3]) or redis.call('HEXISTS',KEYS[1],name..'_usage')==0 then
        redis.call('HSET',KEYS[1],name..'_usage',ARGV[pos+1])
    end
    redis.call('HSET',KEYS[1],name..'_window_start',ARGV[pos],name..'_limit',ARGV[pos+2],name..'_window_revision',ARGV[pos+3])
end
redis.call('HSET',KEYS[1],'window_version',ARGV[1],'schema_version',ARGV[15],'quota_id',ARGV[18])
redis.call('EXPIRE',KEYS[1],ARGV[2])
if current~=tonumber(ARGV[1]) and ARGV[16]~='' then
    redis.call('SADD',KEYS[2],ARGV[16])
    redis.call('EXPIRE',KEYS[2],ARGV[17])
end
return redis.call('HGETALL',KEYS[1])
`

func (c *billingCache) SyncUserPlatformQuotaWindows(ctx context.Context, userID int64, platform string, base *service.UserPlatformQuotaCacheEntry, ttl time.Duration, markDirty bool) (*service.UserPlatformQuotaCacheEntry, error) {
	if base == nil || base.DailyWindowStart == nil || base.WeeklyWindowStart == nil || base.MonthlyWindowStart == nil || ttl <= 0 {
		return nil, errors.New("invalid canonical platform quota window")
	}
	args := []any{base.WindowVersion, int64(ttl.Seconds())}
	for _, window := range []struct {
		start *time.Time
		usage float64
		limit *float64
	}{
		{base.DailyWindowStart, base.DailyUsageUSD, base.DailyLimitUSD},
		{base.WeeklyWindowStart, base.WeeklyUsageUSD, base.WeeklyLimitUSD},
		{base.MonthlyWindowStart, base.MonthlyUsageUSD, base.MonthlyLimitUSD},
	} {
		limit := ""
		if window.limit != nil {
			limit = strconv.FormatFloat(*window.limit, 'f', -1, 64)
		}
		args = append(args, window.start.Unix(), window.usage, limit, window.start.UnixMicro())
	}
	member := ""
	if markDirty {
		member = userPlatformQuotaDirtyMember(userID, platform)
	}
	args = append(args, service.UserPlatformQuotaCacheSchemaV1, member, userPlatformQuotaDirtyTTLSeconds, base.QuotaID)
	values, err := c.rdb.Eval(ctx, syncUserPlatformQuotaWindowsScript, []string{userPlatformQuotaCacheKey(userID, platform), userPlatformQuotaDirtySetKey()}, args...).StringSlice()
	if err != nil {
		return nil, err
	}
	fields := make(map[string]string, len(values)/2)
	for i := 0; i < len(values); i += 2 {
		fields[values[i]] = values[i+1]
	}
	return parseUserPlatformQuotaHash(fields), nil
}
