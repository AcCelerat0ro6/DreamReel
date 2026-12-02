package vectorcache

import (
	"context"
	"errors"
	"math"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	embedding "DreamReel/internal/domain/embedding"
	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/redis/go-redis/v9"
)

type readerFunc func(context.Context, []int64) (map[int64][]float64, error)

func (f readerFunc) LoadVideoVectors(ctx context.Context, ids []int64) (map[int64][]float64, error) {
	return f(ctx, ids)
}

func vector(value float64) []float64 {
	v := make([]float64, embedding.HashNgramDimension)
	v[0] = value
	return v
}
func testRedis(t *testing.T) *redis.Client {
	t.Helper()
	s := miniredis.NewMiniRedis()
	t.Cleanup(s.Close)
	r := redis.NewClient(&redis.Options{Dialer: func(context.Context, string, string) (net.Conn, error) { return s.Dial() }, MaxRetries: -1})
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// Read the API's exported metrics so that this also checks what operators see.
func counter(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

func TestSamePodCoalescesBeforeObtain(t *testing.T) {
	r := testRedis(t)
	resume := make(chan struct{})
	var dbCalls atomic.Int32
	c := New(r, readerFunc(func(ctx context.Context, ids []int64) (map[int64][]float64, error) {
		dbCalls.Add(1)
		select {
		case <-resume:
			return map[int64][]float64{42: vector(42)}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}), 10)
	c.subscription(true)
	t.Cleanup(func() { c.subscription(false) })
	misses := lookups.WithLabelValues("l1", "miss")
	beforeMisses, beforeLocks := counter(t, misses), counter(t, leaseAttempts)
	var group sync.WaitGroup
	for range 50 {
		group.Go(func() {
			rows, err := c.LoadVideoVectors(t.Context(), []int64{42})
			if err != nil || len(rows[42]) == 0 || rows[42][0] != 42 {
				t.Errorf("cold load failed: %v", err)
			}
		})
	}
	deadline := time.Now().Add(time.Second)
	for counter(t, misses)-beforeMisses < 50 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	overlapped := counter(t, misses) - beforeMisses
	close(resume)
	group.Wait()
	locks := counter(t, leaseAttempts) - beforeLocks
	if overlapped != 50 || locks != 1 || dbCalls.Load() != 1 {
		t.Fatalf("overlapping requests=%v, obtains=%v, DB calls=%d", overlapped, locks, dbCalls.Load())
	}
}

func TestMixedBatchAndBinaryTTL(t *testing.T) {
	r := testRedis(t)
	ctx := t.Context()
	zero := vector(math.Copysign(0, -1))
	data, _ := keys(embedding.HashNgramModel, 2)
	r.Set(ctx, data, encode(zero), time.Hour)
	bad, _ := keys(embedding.HashNgramModel, 3)
	r.Set(ctx, bad, "bad", time.Hour)
	var batches [][]int64
	c := New(r, readerFunc(func(ctx context.Context, ids []int64) (map[int64][]float64, error) {
		batches = append(batches, slices.Clone(ids))
		return map[int64][]float64{3: vector(3), 4: vector(math.NaN())}, nil
	}), 10)
	c.subscription(true)
	c.local.Load().Set(1, vector(1))
	for range 2 {
		values, err := c.LoadVideoVectors(ctx, []int64{1, 2, 3, 4, 5, 3})
		if err != nil || len(values) != 3 || values[1][0] != 1 || !math.Signbit(values[2][0]) || values[3][0] != 3 {
			t.Fatalf("incorrect mixed batch: len=%d err=%v", len(values), err)
		}
	}
	for _, b := range batches {
		slices.Sort(b)
	}
	if len(batches) != 2 || !slices.Equal(batches[0], []int64{3, 4, 5}) || !slices.Equal(batches[1], []int64{4, 5}) {
		t.Fatalf("DB batches: %v", batches)
	}
	if n := r.StrLen(ctx, bad).Val(); n != 1024 {
		t.Fatalf("payload: %d", n)
	}
	if ttl := r.PTTL(ctx, bad).Val(); ttl < 288*time.Minute || ttl > 432*time.Minute {
		t.Fatalf("TTL: %v", ttl)
	}
}

func TestColdKeyAcrossTwoAPIs(t *testing.T) {
	r := testRedis(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var loads atomic.Int32
	source := readerFunc(func(ctx context.Context, ids []int64) (map[int64][]float64, error) {
		if loads.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return map[int64][]float64{42: vector(42)}, nil
	})
	a, b := New(r, source, 10), New(r, source, 10)
	a.subscription(true)
	b.subscription(true)
	var group sync.WaitGroup
	for i := range 50 {
		c := a
		if i%2 != 0 {
			c = b
		}
		group.Go(func() {
			items, err := c.LoadVideoVectors(t.Context(), []int64{42})
			if err != nil || len(items[42]) == 0 || items[42][0] != 42 {
				t.Errorf("cold result: %v", err)
			}
		})
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("DB was never reached")
	}
	close(release)
	group.Wait()
	if loads.Load() != 1 {
		t.Fatalf("DB ran %d times", loads.Load())
	}
}

func TestLateOwnerCannotPopulateEitherCache(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		t.Run(map[bool]string{false: "recalculated", true: "deleted"}[deleted], func(t *testing.T) {
			r := testRedis(t)
			started, resume := make(chan struct{}), make(chan struct{})
			var loads atomic.Int32
			c := New(r, readerFunc(func(ctx context.Context, ids []int64) (map[int64][]float64, error) {
				if loads.Add(1) == 1 {
					close(started)
					select {
					case <-resume:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					return map[int64][]float64{42: vector(1)}, nil
				}
				if deleted {
					return nil, nil
				}
				return map[int64][]float64{42: vector(2)}, nil
			}), 10)
			c.subscription(true)
			result := make(chan error, 1)
			go func() {
				items, err := c.LoadVideoVectors(t.Context(), []int64{42})
				v := items[42]
				if err == nil && (deleted && v != nil || !deleted && (len(v) == 0 || v[0] != 2)) {
					err = errors.New("stale read result")
				}
				result <- err
			}()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("no query")
			}
			data, lock := keys(embedding.HashNgramModel, 42)
			if err := r.Del(t.Context(), data, lock).Err(); err != nil {
				t.Fatal(err)
			}
			// Deliberately delay the L1 broadcast: the revoked SQL result alone must be rejected.
			close(resume)
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			v, present := c.local.Load().GetIfPresent(42)
			raw, err := r.Get(t.Context(), data).Result()
			if deleted {
				if present || !errors.Is(err, redis.Nil) {
					t.Fatal("deleted vector cached")
				}
			} else if err != nil || !present || v[0] != 2 || decode(raw)[0] != 2 {
				t.Fatal("stale vector cached")
			}
		})
	}
}
