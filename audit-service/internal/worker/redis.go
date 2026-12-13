package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	StreamCrawlJobs    = "stream:crawl_jobs"
	StreamCrawlJobsDLQ = "stream:crawl_jobs:dlq"
	ConsumerGroupCrawl = "audit-workers"
	StreamReportJobs   = "stream:report_jobs"
)

var deleteIfMatchesScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("DEL", KEYS[1])
end
return 0
`)

// StreamMessage represents a job message pulled from stream:crawl_jobs.
type StreamMessage struct {
	ID            string
	AuditID       string
	URL           string
	MaxPages      int
	RequestID     string
	DeliveryCount int64
}

// AuditEvent is published to Redis Pub/Sub for real-time SSE subscribers.
type AuditEvent struct {
	AuditID      string `json:"audit_id"`
	Status       string `json:"status"`
	Stage        string `json:"stage"`
	Progress     int    `json:"progress"`
	PagesCrawled int    `json:"pages_crawled"`
	MaxPages     int    `json:"max_pages"`
	Message      string `json:"message,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
	Timestamp    string `json:"timestamp"`
}

// QueueClient abstracts Redis Streams, Pub/Sub, and cache operations.
type QueueClient interface {
	EnsureConsumerGroup(ctx context.Context) error
	ReadJob(ctx context.Context, consumer string, block time.Duration) (*StreamMessage, error)
	ClaimStaleJobs(ctx context.Context, consumer string, minIdle time.Duration, count int64) ([]StreamMessage, error)
	AckJob(ctx context.Context, msgID string) error
	SendToDLQ(ctx context.Context, msg StreamMessage, reason string) error
	EnqueueReportJob(ctx context.Context, auditID, requestID string) error
	PublishEvent(ctx context.Context, ev AuditEvent) error
	DeleteCacheIfMatches(ctx context.Context, cacheKey, auditID string) error
	Ping(ctx context.Context) error
}

// RedisQueue implements QueueClient using go-redis.
type RedisQueue struct {
	rdb *redis.Client
}

// NewRedisQueue connects to Redis and validates connectivity.
func NewRedisQueue(ctx context.Context, redisURL string) (*RedisQueue, error) {
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, err
	}
	rdb := redis.NewClient(opts)
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		return nil, err
	}
	return &RedisQueue{rdb: rdb}, nil
}

// Close closes the underlying Redis client.
func (q *RedisQueue) Close() error {
	if q.rdb != nil {
		return q.rdb.Close()
	}
	return nil
}

// Ping verifies Redis connectivity.
func (q *RedisQueue) Ping(ctx context.Context) error {
	return q.rdb.Ping(ctx).Err()
}

// EnsureConsumerGroup initializes stream:crawl_jobs and the audit-workers consumer group.
func (q *RedisQueue) EnsureConsumerGroup(ctx context.Context) error {
	err := q.rdb.XGroupCreateMkStream(ctx, StreamCrawlJobs, ConsumerGroupCrawl, "0").Err()
	if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		return err
	}
	return nil
}

// ReadJob blocks up to block waiting for one crawl job message.
func (q *RedisQueue) ReadJob(ctx context.Context, consumer string, block time.Duration) (*StreamMessage, error) {
	streams, err := q.rdb.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group:    ConsumerGroupCrawl,
		Consumer: consumer,
		Streams:  []string{StreamCrawlJobs, ">"},
		Count:    1,
		Block:    block,
	}).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		return nil, err
	}
	for _, s := range streams {
		for _, m := range s.Messages {
			parsed := parseStreamMessage(m, 1)
			return &parsed, nil
		}
	}
	return nil, nil
}

// ClaimStaleJobs reclaims unacknowledged jobs idle longer than minIdle (crash recovery).
func (q *RedisQueue) ClaimStaleJobs(ctx context.Context, consumer string, minIdle time.Duration, count int64) ([]StreamMessage, error) {
	msgs, _, err := q.rdb.XAutoClaim(ctx, &redis.XAutoClaimArgs{
		Stream:   StreamCrawlJobs,
		Group:    ConsumerGroupCrawl,
		Consumer: consumer,
		MinIdle:  minIdle,
		Start:    "0-0",
		Count:    count,
	}).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		return nil, err
	}

	out := make([]StreamMessage, 0, len(msgs))
	for _, m := range msgs {
		deliveries := int64(2)
		if pending, pErr := q.rdb.XPendingExt(ctx, &redis.XPendingExtArgs{
			Stream: StreamCrawlJobs,
			Group:  ConsumerGroupCrawl,
			Start:  m.ID,
			End:    m.ID,
			Count:  1,
		}).Result(); pErr == nil && len(pending) > 0 {
			deliveries = pending[0].RetryCount
		}
		out = append(out, parseStreamMessage(m, deliveries))
	}
	return out, nil
}

func parseStreamMessage(m redis.XMessage, deliveries int64) StreamMessage {
	maxPages := 10
	if rawMax, ok := m.Values["max_pages"]; ok {
		if parsed, err := strconv.Atoi(fmt.Sprint(rawMax)); err == nil && parsed > 0 {
			maxPages = parsed
		}
	}
	return StreamMessage{
		ID:            m.ID,
		AuditID:       stringVal(m.Values["audit_id"]),
		URL:           stringVal(m.Values["url"]),
		MaxPages:      maxPages,
		RequestID:     stringVal(m.Values["request_id"]),
		DeliveryCount: deliveries,
	}
}

func stringVal(v any) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

// AckJob acknowledges completion of a stream message.
func (q *RedisQueue) AckJob(ctx context.Context, msgID string) error {
	return q.rdb.XAck(ctx, StreamCrawlJobs, ConsumerGroupCrawl, msgID).Err()
}

// SendToDLQ records a failed job message into stream:crawl_jobs:dlq.
func (q *RedisQueue) SendToDLQ(ctx context.Context, msg StreamMessage, reason string) error {
	return q.rdb.XAdd(ctx, &redis.XAddArgs{
		Stream: StreamCrawlJobsDLQ,
		MaxLen: 5000,
		Approx: true,
		Values: map[string]any{
			"original_id": msg.ID,
			"audit_id":    msg.AuditID,
			"url":         msg.URL,
			"max_pages":   strconv.Itoa(msg.MaxPages),
			"request_id":  msg.RequestID,
			"reason":      reason,
			"failed_at":   time.Now().UTC().Format(time.RFC3339),
		},
	}).Err()
}

// EnqueueReportJob dispatches a completed crawl job to report-service via stream:report_jobs.
func (q *RedisQueue) EnqueueReportJob(ctx context.Context, auditID, requestID string) error {
	return q.rdb.XAdd(ctx, &redis.XAddArgs{
		Stream: StreamReportJobs,
		MaxLen: 10000,
		Approx: true,
		Values: map[string]any{
			"audit_id":   auditID,
			"request_id": requestID,
		},
	}).Err()
}

// PublishEvent broadcasts a progress update on pubsub:audit_events:{audit_id}.
func (q *RedisQueue) PublishEvent(ctx context.Context, ev AuditEvent) error {
	payload, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	channel := fmt.Sprintf("pubsub:audit_events:%s", ev.AuditID)
	return q.rdb.Publish(ctx, channel, string(payload)).Err()
}

// DeleteCacheIfMatches removes cacheKey only if it currently stores auditID.
func (q *RedisQueue) DeleteCacheIfMatches(ctx context.Context, cacheKey, auditID string) error {
	return deleteIfMatchesScript.Run(ctx, q.rdb, []string{cacheKey}, auditID).Err()
}
