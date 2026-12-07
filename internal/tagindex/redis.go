// Package tagindex stores Surrogate-Key tag membership in Redis sets so the
// edge can purge every object carrying a tag without scanning the keyspace.
package tagindex

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

// Redis is a Redis-backed TagIndex.
type Redis struct {
	client *redis.Client
	prefix string
}

// NewRedis creates a tag index. keyPrefix should match the edge's Redis key
// prefix so tag sets are easy to identify.
func NewRedis(client *redis.Client, keyPrefix string) *Redis {
	return &Redis{client: client, prefix: keyPrefix + "tags:"}
}

// Add records that key belongs to each tag. Tag sets live slightly longer
// than the cached object so a purge can still find it near expiry.
func (r *Redis) Add(ctx context.Context, key string, tags []string, ttl time.Duration) error {
	if len(tags) == 0 {
		return nil
	}
	expiry := ttl + time.Hour
	if expiry < time.Hour {
		expiry = time.Hour
	}

	pipe := r.client.Pipeline()
	for _, tag := range tags {
		setKey := r.prefix + tag
		pipe.SAdd(ctx, setKey, key)
		pipe.Expire(ctx, setKey, expiry)
	}
	_, err := pipe.Exec(ctx)
	return err
}

// Keys returns the cache keys tagged with tag.
func (r *Redis) Keys(ctx context.Context, tag string) ([]string, error) {
	return r.client.SMembers(ctx, r.prefix+tag).Result()
}

// Remove deletes the tag's membership set.
func (r *Redis) Remove(ctx context.Context, tag string) error {
	return r.client.Del(ctx, r.prefix+tag).Err()
}
