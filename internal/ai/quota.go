package ai

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

// Quota caps the turns a store's model key pays for on one surface: per
// store per clock hour, and per caller per store per UTC day (the chat's
// visitor, httpmw.ClientBucket; the editor's staff member). The counters
// live in Redis so every gateway pod spends from the same budget — a
// per-minute limiter in front of a surface is per pod and per IP, which a
// caller rotating addresses walks straight past.
type Quota struct {
	rdb *redis.Client
	// feature names the surface's family of keys,
	// ag:{schema}:<feature>:quota:, and caller what its callers are named
	// under it.
	feature, caller string
	storePerHour    int
	callerPerDay    int
}

// NewQuota builds the quota of the surface whose usage is reported as
// feature (FeatureChat, FeatureBuilder), its callers counted under caller
// ("visitor", "staff").
func NewQuota(
	rdb *redis.Client, feature, caller string,
	storePerHour, callerPerDay int,
) *Quota {
	return &Quota{rdb: rdb, feature: feature, caller: caller,
		storePerHour: storePerHour, callerPerDay: callerPerDay}
}

// takeTurn counts the turn against both windows only when both have room,
// so a refused turn spends nothing: a caller locked out for the day does
// not also drain the store's hourly budget. KEYS: store, caller counter.
// ARGV: store limit, caller limit, store TTL (s), caller TTL (s).
// Returns 0 when the turn is taken, else the full window: 1 the store's,
// 2 the caller's (the caller's wins when both are, as it lasts longer).
var takeTurn = redis.NewScript(`
local store = tonumber(redis.call('GET', KEYS[1]) or '0')
local caller = tonumber(redis.call('GET', KEYS[2]) or '0')
if caller >= tonumber(ARGV[2]) then
  return 2
end
if store >= tonumber(ARGV[1]) then
  return 1
end
redis.call('INCR', KEYS[1])
redis.call('EXPIRE', KEYS[1], ARGV[3], 'NX')
redis.call('INCR', KEYS[2])
redis.call('EXPIRE', KEYS[2], ARGV[4], 'NX')
return 0
`)

// Allow spends a turn from the store's and the caller's budgets when both
// have one left, and returns 0. Otherwise it spends nothing and returns
// how long until the full window resets.
func (q *Quota) Allow(
	ctx context.Context, schema, caller string, now time.Time,
) (time.Duration, error) {
	now = now.UTC()
	hour := now.Truncate(time.Hour)
	day := now.Truncate(24 * time.Hour)
	prefix := "ag:" + schema + ":" + q.feature + ":quota:"
	keys := []string{
		prefix + "store:" + hour.Format("2006010215"),
		prefix + q.caller + ":" + caller + ":" + day.Format("20060102"),
	}
	hourEnd, dayEnd := hour.Add(time.Hour), day.Add(24*time.Hour)
	// Expire at the window's end, plus a minute so a key never outlives
	// its window by less than clock skew between pods and Redis.
	storeTTL := int(hourEnd.Sub(now).Seconds()) + 60
	callerTTL := int(dayEnd.Sub(now).Seconds()) + 60
	full, err := takeTurn.Run(ctx, q.rdb, keys,
		q.storePerHour, q.callerPerDay, storeTTL, callerTTL).Int()
	switch {
	case err != nil:
		return 0, err
	case full == 1:
		return hourEnd.Sub(now), nil
	case full == 2:
		return dayEnd.Sub(now), nil
	}
	return 0, nil
}
