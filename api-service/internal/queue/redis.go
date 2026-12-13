package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	StreamCrawlJobs = "stream:crawl_jobs"
)

// CrawlJob represents the payload published to stream:crawl_jobs.
type CrawlJob struct {
	AuditID   string
	URL       string
	MaxPages  int
	RequestID string
}

// AuditEvent represents a real-time stage progress payload published over Redis Pub/Sub.
type AuditEvent struct {
	AuditID      string `json:"audit_id"`
	Status       string `json:"status"`
	Stage        string `json:"stage"`
	Progress     int    `json:"progress"`
	PagesCrawled int    `json:"pages_crawled"`
	MaxPages     int    `json:"max_pages"`
	Message      string `json:"message,omitempty"`
	Score        *int   `json:"score,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
	Timestamp    string `json:"timestamp"`
}

// EventSubscription delivers live AuditEvent messages and cleans up on Close.
type EventSubscription interface {
	Events() <-chan AuditEvent
	Close() error
}

// QueueClient abstracts Redis idempotency caching, stream dispatch, Pub/Sub SSE, and rate limiting.
type QueueClient interface {
	GetCachedAuditID(ctx context.Context, key string) (string, error)
	AcquireIdempotency(ctx context.Context, key, auditID string, ttl time.Duration) (bool, error)
	SetCache(ctx context.Context, key, auditID string, ttl time.Duration) error
	DeleteCache(ctx context.Context, key string) error
	EnqueueCrawlJob(ctx context.Context, job CrawlJob) error
	SubscribeAuditEvents(ctx context.Context, auditID string) (EventSubscription, error)
	IncrementWindow(ctx context.Context, key string, window time.Duration) (int64, error)
	Ping(ctx context.Context) error
}

// RedisClient implements QueueClient using go-redis.
type RedisClient struct {
	rdb *redis.Client
}

// NewRedisClient parses redisURL, connects, and pings Redis.
func NewRedisClient(ctx context.Context, redisURL string) (*RedisClient, error) {
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, err
	}
	rdb := redis.NewClient(opts)
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		return nil, err
	}
	return &RedisClient{rdb: rdb}, nil
}

// Close closes the underlying Redis connection pool.
func (c *RedisClient) Close() error {
	if c.rdb != nil {
		return c.rdb.Close()
	}
	return nil
}

// Ping verifies Redis connectivity.
func (c *RedisClient) Ping(ctx context.Context) error {
	return c.rdb.Ping(ctx).Err()
}

// GetCachedAuditID retrieves a cached audit ID if present (returns "", nil on miss).
func (c *RedisClient) GetCachedAuditID(ctx context.Context, key string) (string, error) {
	val, err := c.rdb.Get(ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return val, err
}

// AcquireIdempotency atomically claims key with auditID for ttl using SET NX EX.
func (c *RedisClient) AcquireIdempotency(ctx context.Context, key, auditID string, ttl time.Duration) (bool, error) {
	return c.rdb.SetNX(ctx, key, auditID, ttl).Result()
}

// SetCache unconditionally sets key to auditID for ttl (used when force_refresh=true).
func (c *RedisClient) SetCache(ctx context.Context, key, auditID string, ttl time.Duration) error {
	return c.rdb.Set(ctx, key, auditID, ttl).Err()
}

// DeleteCache deletes a stale cache entry.
func (c *RedisClient) DeleteCache(ctx context.Context, key string) error {
	return c.rdb.Del(ctx, key).Err()
}

// EnqueueCrawlJob appends a job to stream:crawl_jobs.
func (c *RedisClient) EnqueueCrawlJob(ctx context.Context, job CrawlJob) error {
	return c.rdb.XAdd(ctx, &redis.XAddArgs{
		Stream: StreamCrawlJobs,
		MaxLen: 10000,
		Approx: true,
		Values: map[string]any{
			"audit_id":   job.AuditID,
			"url":        job.URL,
			"max_pages":  strconv.Itoa(job.MaxPages),
			"request_id": job.RequestID,
		},
	}).Err()
}

// IncrementWindow atomically increments a rate-limit window counter and sets expiry on creation.
func (c *RedisClient) IncrementWindow(ctx context.Context, key string, window time.Duration) (int64, error) {
	pipe := c.rdb.TxPipeline()
	incr := pipe.Incr(ctx, key)
	pipe.ExpireNX(ctx, key, window)
	if _, err := pipe.Exec(ctx); err != nil {
		return 0, err
	}
	return incr.Val(), nil
}

// AuditEventChannel returns the Redis Pub/Sub channel name for auditID.
func AuditEventChannel(auditID string) string {
	return fmt.Sprintf("pubsub:audit_events:%s", auditID)
}

type redisSub struct {
	pubsub *redis.PubSub
	ch     chan AuditEvent
	cancel context.CancelFunc
}

func (s *redisSub) Events() <-chan AuditEvent {
	return s.ch
}

func (s *redisSub) Close() error {
	s.cancel()
	return s.pubsub.Close()
}

// SubscribeAuditEvents subscribes to live progress events for auditID.
func (c *RedisClient) SubscribeAuditEvents(ctx context.Context, auditID string) (EventSubscription, error) {
	subCtx, cancel := context.WithCancel(ctx)
	pubsub := c.rdb.Subscribe(subCtx, AuditEventChannel(auditID))
	if _, err := pubsub.Receive(subCtx); err != nil {
		cancel()
		_ = pubsub.Close()
		return nil, err
	}

	out := make(chan AuditEvent, 32)
	msgCh := pubsub.Channel()

	go func() {
		defer close(out)
		for {
			select {
			case <-subCtx.Done():
				return
			case msg, ok := <-msgCh:
				if !ok {
					return
				}
				var ev AuditEvent
				if err := json.Unmarshal([]byte(msg.Payload), &ev); err != nil {
					continue
				}
				select {
				case out <- ev:
				case <-subCtx.Done():
					return
				}
			}
		}
	}()

	return &redisSub{pubsub: pubsub, ch: out, cancel: cancel}, nil
}
