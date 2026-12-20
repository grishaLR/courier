package registry

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// Whose live streams notify someone, besides the people they added.
const (
	LiveOff     = "off" // the default: hearing of streams is opted into
	LiveMutuals = "mutuals"
	LiveFollows = "follows"
)

// MaxLivePeople is how many people one account can add.
const MaxLivePeople = 100

// livePushOffFor is how long a streamer's ask for no notifications is
// listed after their last stream that made it.
const livePushOffFor = 180 * 24 * time.Hour

// livePushOffKey is every streamer whose latest stream asked for no
// notifications, by when that was last seen.
const livePushOffKey = "live_push_off"

func liveLevelKey(did string) string  { return "live_level:" + did }
func livePeopleKey(did string) string { return "live_people:" + did }

var (
	ErrBadLiveLevel      = errors.New("bad live stream setting")
	ErrTooManyLivePeople = fmt.Errorf("at most %d people can be added", MaxLivePeople)
)

// LiveLevel is whose streams notify did: off until chosen.
func (r *Registry) LiveLevel(ctx context.Context, did string) (string, error) {
	v, err := r.rdb.Get(ctx, liveLevelKey(did)).Result()
	if err != nil && err != redis.Nil {
		return "", err
	}
	if v != LiveMutuals && v != LiveFollows {
		return LiveOff, nil
	}
	return v, nil
}

// SetLiveLevel saves whose streams notify did.
func (r *Registry) SetLiveLevel(ctx context.Context, did, level string) error {
	if level != LiveOff && level != LiveMutuals && level != LiveFollows {
		return fmt.Errorf("%w: %q", ErrBadLiveLevel, level)
	}
	return r.rdb.Set(ctx, liveLevelKey(did), level, userPrefsTTL).Err()
}

// addLivePersonScript adds one person unless the list is full, in one
// step. Adding someone again keeps their place.
var addLivePersonScript = redis.NewScript(`
if not redis.call('ZSCORE', KEYS[1], ARGV[1]) then
	if redis.call('ZCARD', KEYS[1]) >= tonumber(ARGV[3]) then return 0 end
	redis.call('ZADD', KEYS[1], ARGV[2], ARGV[1])
end
redis.call('EXPIRE', KEYS[1], ARGV[4])
return 1
`)

// AddLivePerson makes streamer's streams notify did, whatever the level.
func (r *Registry) AddLivePerson(ctx context.Context, did, streamer string) error {
	ok, err := addLivePersonScript.Run(ctx, r.rdb, []string{livePeopleKey(did)},
		streamer, time.Now().UnixMilli(), MaxLivePeople, int(userPrefsTTL/time.Second)).Int()
	if err != nil {
		return err
	}
	if ok == 0 {
		return ErrTooManyLivePeople
	}
	return nil
}

// RemoveLivePerson undoes AddLivePerson.
func (r *Registry) RemoveLivePerson(ctx context.Context, did, streamer string) error {
	return r.rdb.ZRem(ctx, livePeopleKey(did), streamer).Err()
}

// LivePeople is who did added, the latest first.
func (r *Registry) LivePeople(ctx context.Context, did string) ([]string, error) {
	return r.rdb.ZRevRange(ctx, livePeopleKey(did), 0, -1).Result()
}

// HasLivePerson says whether did added streamer.
func (r *Registry) HasLivePerson(ctx context.Context, did, streamer string) (bool, error) {
	err := r.rdb.ZScore(ctx, livePeopleKey(did), streamer).Err()
	if err == redis.Nil {
		return false, nil
	}
	return err == nil, err
}

// SetLivePushOff remembers whether streamer's latest stream asked for no
// notifications.
func (r *Registry) SetLivePushOff(ctx context.Context, streamer string, off bool) error {
	if !off {
		return r.rdb.ZRem(ctx, livePushOffKey, streamer).Err()
	}
	now := time.Now()
	pipe := r.rdb.Pipeline()
	pipe.ZAdd(ctx, livePushOffKey, redis.Z{Score: float64(now.Unix()), Member: streamer})
	pipe.ZRemRangeByScore(ctx, livePushOffKey, "-inf", strconv.FormatInt(now.Add(-livePushOffFor).Unix(), 10))
	_, err := pipe.Exec(ctx)
	return err
}

// LivePushOff is the streamers whose latest stream asked for no
// notifications, at most max, the most recently seen first.
func (r *Registry) LivePushOff(ctx context.Context, max int) ([]string, error) {
	return r.rdb.ZRevRange(ctx, livePushOffKey, 0, int64(max-1)).Result()
}

// IsLivePushOff says whether streamer's latest stream did.
func (r *Registry) IsLivePushOff(ctx context.Context, streamer string) (bool, error) {
	err := r.rdb.ZScore(ctx, livePushOffKey, streamer).Err()
	if err == redis.Nil {
		return false, nil
	}
	return err == nil, err
}
