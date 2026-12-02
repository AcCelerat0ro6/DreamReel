package vectorcache

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"math/rand/v2"
	"strconv"
	"sync/atomic"
	"time"

	embedding "DreamReel/internal/domain/embedding"

	"github.com/bsm/redislock"
	"github.com/maypok86/otter/v2"
	"github.com/maypok86/otter/v2/stats"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/errgroup"
)

const (
	loadTimeout = 2 * time.Second
	leaseTTL    = 4 * time.Second
	vectorBytes = embedding.HashNgramDimension * 8
)

type Reader interface {
	LoadVideoVectors(context.Context, []int64) (map[int64][]float64, error)
}

// Each instance reads one model. Only a live invalidation subscription enables L1.
type Cache struct {
	client   *redis.Client
	locker   *redislock.Client
	source   Reader
	capacity int
	local    atomic.Pointer[otter.Cache[int64, []float64]]
}

func New(client *redis.Client, source Reader, capacity int) *Cache {
	if capacity <= 0 {
		capacity = 10_000
	}
	return &Cache{client: client, locker: redislock.New(client), source: source, capacity: capacity}
}

type l1Stats struct{ stats.NoopRecorder }

func (*l1Stats) RecordHits(n int)   { lookups.WithLabelValues("l1", "hit").Add(float64(n)) }
func (*l1Stats) RecordMisses(n int) { lookups.WithLabelValues("l1", "miss").Add(float64(n)) }

func (c *Cache) subscription(ready bool) {
	if !ready {
		if old := c.local.Swap(nil); old != nil {
			old.StopAllGoroutines()
		}
		subscriptionReady.Set(0)
		return
	}
	// Start a new generation. Old in-flight loaders can only populate their old cache.
	c.local.Store(otter.Must(&otter.Options[int64, []float64]{MaximumSize: c.capacity,
		ExpiryCalculator: otter.ExpiryWriting[int64, []float64](2 * time.Minute), StatsRecorder: &l1Stats{}}))
	subscriptionReady.Set(1)
}

func (c *Cache) invalidateLocal(model string, id int64) {
	if l1 := c.local.Load(); l1 != nil && model == embedding.HashNgramModel {
		l1.Invalidate(id)
	}
}

func keys(model string, id int64) (data, lease string) {
	base := "rec:vec:v1:" + model + ":" + strconv.FormatInt(id, 10)
	return base + ":f64le", base + ":load-lock"
}

func encode(v []float64) []byte {
	if len(v) != embedding.HashNgramDimension {
		return nil
	}
	buf := make([]byte, vectorBytes)
	for i, x := range v {
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil
		}
		binary.LittleEndian.PutUint64(buf[8*i:], math.Float64bits(x))
	}
	return buf
}
func decode(raw string) []float64 {
	if len(raw) != vectorBytes {
		return nil
	}
	buf := []byte(raw)
	v := make([]float64, embedding.HashNgramDimension)
	for i := range v {
		v[i] = math.Float64frombits(binary.LittleEndian.Uint64(buf[8*i:]))
		if math.IsNaN(v[i]) || math.IsInf(v[i], 0) {
			return nil
		}
	}
	return v
}

func entryTTL() time.Duration {
	return 6*time.Hour - 72*time.Minute + rand.N(144*time.Minute+time.Millisecond)
}

func (c *Cache) LoadVideoVectors(ctx context.Context, ids []int64) (map[int64][]float64, error) {
	ctx, cancel := context.WithTimeout(ctx, loadTimeout)
	defer cancel()
	if l1 := c.local.Load(); l1 != nil {
		result, err := l1.BulkGet(ctx, ids, otter.BulkLoaderFunc[int64, []float64](c.load))
		if err == nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return result, err
	}
	return c.load(ctx, ids)
}

func (c *Cache) read(ctx context.Context, ids []int64, found map[int64][]float64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	dataKeys := make([]string, len(ids))
	for i, id := range ids {
		dataKeys[i], _ = keys(embedding.HashNgramModel, id)
	}
	values, err := c.client.MGet(ctx, dataKeys...).Result()
	if err != nil {
		return nil, err
	}
	var missing []int64
	for i, raw := range values {
		if s, ok := raw.(string); ok {
			if vec := decode(s); vec != nil {
				found[ids[i]] = vec
				continue
			}
		}
		missing = append(missing, ids[i])
	}
	lookups.WithLabelValues("l2", "hit").Add(float64(len(ids) - len(missing)))
	lookups.WithLabelValues("l2", "miss").Add(float64(len(missing)))
	return missing, nil
}

func (c *Cache) load(ctx context.Context, ids []int64) (map[int64][]float64, error) {
	found := make(map[int64][]float64, len(ids))
	pending := make([]int64, 0, len(ids))
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id > 0 && !seen[id] {
			seen[id] = true
			pending = append(pending, id)
		}
	}
	for len(pending) > 0 {
		missing, err := c.read(ctx, pending, found)
		if err != nil {
			return nil, err
		}
		if len(missing) == 0 {
			break
		}
		pending, err = c.rebuild(ctx, missing, found)
		if err != nil {
			return nil, err
		}
		if len(pending) > 0 {
			start := time.Now()
			select {
			case <-ctx.Done():
				leaseWait.Observe(time.Since(start).Seconds())
				return nil, ctx.Err()
			case <-time.After(10*time.Millisecond + rand.N(15*time.Millisecond)):
				leaseWait.Observe(time.Since(start).Seconds())
			}
		}
	}
	return found, nil
}

// Claim each distinct key once per round. Finish the owned batch before waiting
// on other owners, so intersecting batches never wait for one another's locks.
func (c *Cache) rebuild(ctx context.Context, ids []int64, found map[int64][]float64) (pending []int64, err error) {
	leaseAttempts.Add(float64(len(ids)))
	locks := make([]*redislock.Lock, len(ids))
	var group errgroup.Group
	for i, id := range ids {
		group.Go(func() error {
			_, key := keys(embedding.HashNgramModel, id)
			lock, err := c.locker.Obtain(ctx, key, leaseTTL, nil)
			if errors.Is(err, redislock.ErrNotObtained) && ctx.Err() == nil {
				return nil
			}
			locks[i] = lock
			return err
		})
	}
	err = group.Wait()
	owned := make(map[int64]*redislock.Lock, len(ids))
	ownedIDs := make([]int64, 0, len(ids))
	for i, lock := range locks {
		if lock == nil {
			pending = append(pending, ids[i])
			continue
		}
		owned[ids[i]] = lock
		ownedIDs = append(ownedIDs, ids[i])
	}
	defer releaseRemaining(ctx, owned)
	if err != nil || len(owned) == 0 {
		return pending, err
	}
	missing, err := c.read(ctx, ownedIDs, found)
	if err != nil || len(missing) == 0 {
		return pending, err
	}
	dbIDs.Observe(float64(len(missing)))
	rows, err := c.source.LoadVideoVectors(ctx, missing)
	if err != nil {
		return nil, err
	}
	pipe := c.client.Pipeline()
	commands := make([]*redis.Cmd, len(missing))
	for i, id := range missing {
		data, lease := keys(embedding.HashNgramModel, id)
		commands[i] = pipe.Eval(ctx, commitVector, []string{data, lease}, owned[id].Token(), encode(rows[id]), entryTTL().Milliseconds())
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	for i, id := range missing {
		status, err := commands[i].Int()
		if err != nil {
			return nil, err
		}
		delete(owned, id) // script either released our lock, or found it already gone
		switch status {
		case 1:
			found[id] = rows[id]
		case 0:
			rejectedFills.Inc()
			pending = append(pending, id)
		case -1:
			// Authoritative miss or invalid DB vector; omit it from L1 as well.
		}
	}
	return pending, nil
}

func releaseRemaining(parent context.Context, locks map[int64]*redislock.Lock) {
	if len(locks) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 100*time.Millisecond)
	defer cancel()
	var group errgroup.Group
	for _, lock := range locks {
		group.Go(func() error { return lock.Release(ctx) })
	}
	_ = group.Wait() // owner-checked release; expiry covers network failure
}

const commitVector = `
if redis.call('GET',KEYS[2]) ~= ARGV[1] then return 0 end
if string.len(ARGV[2]) == 0 then
  redis.call('DEL',KEYS[1],KEYS[2])
  return -1
end
redis.call('SET',KEYS[1],ARGV[2],'PX',ARGV[3])
redis.call('DEL',KEYS[2])
return 1`
