package vectorcache

import (
	"context"

	"DreamReel/internal/infra/config"
	"DreamReel/internal/infra/mq"
	"DreamReel/internal/infra/persistence/vectoroutbox"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// Start runs delivery even on DB-only readers during rollout. A worker passes a
// nil cache, so it publishes invalidations without allocating an L1 or queue.
func Start(ctx context.Context, db *gorm.DB, rdb *redis.Client, c *Cache, cfg config.RabbitMQConfig) vectoroutbox.AfterCommit {
	bus := mq.NewVectorBroadcast(cfg)
	if cfg.URL != "" {
		if c == nil {
			go bus.Run(ctx, nil, nil)
		} else {
			go bus.Run(ctx, c.subscription, c.invalidateLocal)
		}
	}
	evict := func(e vectoroutbox.Event) {
		if c != nil {
			c.invalidateLocal(e.Model, e.VideoID)
		}
	}
	r := vectoroutbox.Relay{DB: db, Invalidate: func(ctx context.Context, e vectoroutbox.Event) error {
		data, lock := keys(e.Model, e.VideoID)
		err := rdb.Del(ctx, data, lock).Err()
		evict(e)
		if err != nil {
			return err
		}
		return bus.Publish(ctx, e)
	}}
	go r.Run(ctx, oldestPending.Set)
	return func(ctx context.Context, e vectoroutbox.Event) {
		r.Try(ctx, e)
		// Another relay may have claimed this row before our fast path.
		evict(e)
	}
}
