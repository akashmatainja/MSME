// Package queue carries every machine reading from the ingest paths to
// Postgres, the alert engine and the live WebSocket feed.
//
// With REDIS_URL set:
//
//	Publish        XADD to the "readings:stream" stream (every reading, kept for
//	               REDIS_STREAM_RETENTION, default 1h)
//	db-writer      consumer group: inserts readings marked Store into
//	               machine_stats, runs alerts.EvaluateStats, then XACKs. Postgres
//	               stays downsampled because only Store readings are inserted.
//	fan-out        XREAD of new entries: updates the live:latest:{machine_id}
//	               hashes and calls hub.GlobalHub.Broadcast
//	hub.ServeWS    sends the live:latest snapshot when a socket opens
//
// The workers run only on the long-running server (StartWorkers in main.go).
// The Vercel adapter only publishes, so its readings reach the WebSocket clients
// of the Railway server through Redis. Without REDIS_URL, or when an XADD
// fails, readings are stored, evaluated and broadcast in-process as before.
package queue

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/companyuser/backend/alerts"
	"github.com/companyuser/backend/config"
	"github.com/companyuser/backend/database"
	"github.com/companyuser/backend/hub"
	"github.com/companyuser/backend/models"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm/clause"
)

const (
	streamKey      = "readings:stream"
	dbGroup        = "db-writer"
	latestPrefix   = "live:latest:" // hash per machine: metric_key → MetricPayload JSON
	latestMachines = "live:machines"
	latestTTL      = 10 * time.Minute

	// LiveWindow: only readings this recent are broadcast or kept in the live
	// snapshot, so a gateway replaying its offline buffer doesn't flash old
	// values on dashboards.
	LiveWindow = 2 * time.Minute

	readBatch    = 200
	blockFor     = 5 * time.Second
	retryBackoff = 5 * time.Second
	opTimeout    = 5 * time.Second

	// Entries delivered to a consumer but not acknowledged for claimIdle belong
	// to a server that is gone (each deploy usually gets a new hostname, hence a
	// new consumer name); the running db-writer takes them over.
	claimIdle  = time.Minute
	claimEvery = time.Minute
)

// Reading is one metric value. Store marks the readings that go to
// machine_stats; the others are only live (and kept in the Redis stream).
type Reading struct {
	ID        uuid.UUID      `json:"id"` // machine_stats.id; set by Publish when Store
	MachineID uuid.UUID      `json:"m"`
	CompanyID uuid.UUID      `json:"c"`
	MetricKey string         `json:"k"`
	Value     float64        `json:"v"`
	Ts        time.Time      `json:"t"`
	Unit      string         `json:"u,omitempty"`
	Source    string         `json:"s,omitempty"`    // live feed source: opcua_sim | opcua_real | …
	Meta      map[string]any `json:"meta,omitempty"` // machine_stats.meta (default: unit + source)
	Store     bool           `json:"st,omitempty"`
}

var rdb *redis.Client

// Init connects to Redis when REDIS_URL is set. Call once after config.Load,
// from both entry points.
func Init() {
	if config.Cfg.RedisURL == "" {
		log.Println("[QUEUE] REDIS_URL not set: readings are handled in-process")
		return
	}
	opt, err := redis.ParseURL(config.Cfg.RedisURL)
	if err != nil {
		log.Fatalf("REDIS_URL is invalid: %v", err)
	}
	rdb = redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		// Keep the client: Publish falls back to in-process handling and the
		// workers retry until Redis is reachable.
		log.Printf("[QUEUE] Redis not reachable yet: %v", err)
		return
	}
	log.Printf("[QUEUE] Redis connected, stream retention %s", config.Cfg.RedisRetention)
}

// Enabled reports whether readings go through Redis.
func Enabled() bool { return rdb != nil }

// Publish queues readings. Returns an error only when the readings could not
// be queued nor stored (so ingest handlers can answer 500 and the sender retries).
func Publish(rs []Reading) error {
	if len(rs) == 0 {
		return nil
	}
	now := time.Now().UTC()
	for i := range rs {
		if rs[i].Ts.IsZero() {
			rs[i].Ts = now
		}
		if rs[i].Store && rs[i].ID == uuid.Nil {
			rs[i].ID = uuid.New()
		}
	}

	if rdb != nil {
		data, err := json.Marshal(rs)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
		err = rdb.XAdd(ctx, &redis.XAddArgs{
			Stream: streamKey,
			MinID:  strconv.FormatInt(now.Add(-config.Cfg.RedisRetention).UnixMilli(), 10),
			Approx: true,
			Values: map[string]any{"d": data},
		}).Err()
		cancel()
		if err == nil {
			return nil
		}
		log.Printf("[QUEUE] XADD failed, handling %d reading(s) in-process: %v", len(rs), err)
	}

	broadcast(groupLive(rs, now))
	return store(rs)
}

// StartWorkers starts the db-writer and fan-out loops and the WebSocket
// snapshot. Long-running server only; no-op without Redis.
func StartWorkers() {
	if rdb == nil {
		return
	}
	hub.Snapshot = snapshot
	go dbWriterLoop()
	go fanoutLoop()
	log.Println("[QUEUE] db-writer and fan-out workers started")
}

// ── storage ────────────────────────────────────────────────────────────────

// store inserts the Store readings into machine_stats and evaluates alerts on
// them. Inserts are idempotent (ON CONFLICT DO NOTHING on the id), so a batch
// redelivered after a crash is harmless.
func store(rs []Reading) error {
	stats := make([]models.MachineStat, 0, len(rs))
	for _, r := range rs {
		if !r.Store {
			continue
		}
		meta := r.Meta
		if meta == nil {
			meta = map[string]any{"unit": r.Unit, "source": r.Source}
		}
		stats = append(stats, models.MachineStat{
			ID: r.ID, CompanyID: r.CompanyID, MachineID: r.MachineID, Ts: r.Ts,
			MetricKey: r.MetricKey, MetricValue: r.Value, Meta: meta,
		})
	}
	if len(stats) == 0 {
		return nil
	}
	sort.SliceStable(stats, func(i, j int) bool { return stats[i].Ts.Before(stats[j].Ts) })

	ignoreDup := clause.OnConflict{DoNothing: true}
	if err := database.DB.Clauses(ignoreDup).CreateInBatches(&stats, 500).Error; err != nil {
		if !dbReachable() {
			return err
		}
		// The database is up, so a row is bad (e.g. its machine was deleted).
		// Insert one by one and drop the bad rows instead of blocking the queue.
		ok := stats[:0]
		for _, s := range stats {
			if e := database.DB.Clauses(ignoreDup).Create(&s).Error; e != nil {
				log.Printf("[QUEUE] dropped reading %s/%s: %v", s.MachineID, s.MetricKey, e)
				continue
			}
			ok = append(ok, s)
		}
		stats = ok
	}
	alerts.EvaluateStats(stats)
	return nil
}

func dbReachable() bool {
	sqlDB, err := database.DB.DB()
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	return sqlDB.PingContext(ctx) == nil
}

// ── live feed ──────────────────────────────────────────────────────────────

// groupLive turns recent readings into hub payloads per machine.
func groupLive(rs []Reading, now time.Time) map[string][]hub.MetricPayload {
	out := map[string][]hub.MetricPayload{}
	for _, r := range rs {
		if now.Sub(r.Ts) > LiveWindow {
			continue
		}
		id := r.MachineID.String()
		out[id] = append(out[id], hub.MetricPayload{
			MachineID: id, CompanyID: r.CompanyID.String(), MetricKey: r.MetricKey,
			MetricValue: r.Value, Timestamp: r.Ts, Unit: r.Unit, Source: r.Source,
		})
	}
	return out
}

func broadcast(byMachine map[string][]hub.MetricPayload) {
	if hub.GlobalHub == nil {
		return
	}
	for id, p := range byMachine {
		hub.GlobalHub.Broadcast(id, p)
	}
}

// ── workers ────────────────────────────────────────────────────────────────

func decode(m redis.XMessage) ([]Reading, error) {
	raw, ok := m.Values["d"].(string)
	if !ok {
		return nil, errors.New("missing payload")
	}
	var rs []Reading
	err := json.Unmarshal([]byte(raw), &rs)
	return rs, err
}

// dbWriterLoop stores queued readings. Entries are acknowledged only after
// they are stored, so a crash or a database outage replays them from the
// consumer's pending list. Entries left pending by a previous server are
// claimed by claimAbandoned.
func dbWriterLoop() {
	ctx := context.Background()
	consumer, _ := os.Hostname()
	if consumer == "" {
		consumer = "server"
	}
	ensureGroup := func() {
		// "0": a new group also stores what was queued before it existed
		// (e.g. readings published by the Vercel adapter).
		err := rdb.XGroupCreateMkStream(ctx, streamKey, dbGroup, "0").Err()
		if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
			log.Printf("[QUEUE] create consumer group: %v", err)
		}
	}
	ensureGroup()

	pending := true // drain this consumer's unacknowledged entries first
	var lastClaim time.Time
	for {
		if time.Since(lastClaim) >= claimEvery {
			lastClaim = time.Now()
			n, err := claimAbandoned(ctx, consumer)
			if err != nil && !strings.Contains(err.Error(), "NOGROUP") {
				log.Printf("[QUEUE] claim abandoned entries: %v", err)
			}
			if n > 0 {
				log.Printf("[QUEUE] took over %d unfinished entries from a previous server", n)
				pending = true // they are now in our pending list
			}
		}

		args := &redis.XReadGroupArgs{Group: dbGroup, Consumer: consumer, Count: readBatch, Block: blockFor, Streams: []string{streamKey, ">"}}
		if pending {
			args.Streams[1] = "0"
			args.Block = -1 // history read: never blocks
		}
		res, err := rdb.XReadGroup(ctx, args).Result()
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil {
			if strings.Contains(err.Error(), "NOGROUP") {
				ensureGroup()
			} else {
				log.Printf("[QUEUE] db-writer read: %v", err)
				time.Sleep(retryBackoff)
			}
			continue
		}

		var msgs []redis.XMessage
		if len(res) > 0 {
			msgs = res[0].Messages
		}
		if len(msgs) == 0 {
			pending = false
			continue
		}

		ids := make([]string, 0, len(msgs))
		var rs []Reading
		for _, m := range msgs {
			ids = append(ids, m.ID)
			if m.Values == nil {
				continue // trimmed from the stream before it was stored
			}
			batch, err := decode(m)
			if err != nil {
				log.Printf("[QUEUE] skipping malformed entry %s: %v", m.ID, err)
				continue
			}
			rs = append(rs, batch...)
		}

		if err := store(rs); err != nil {
			log.Printf("[QUEUE] store failed, will retry: %v", err)
			pending = true
			time.Sleep(retryBackoff)
			continue
		}
		if err := rdb.XAck(ctx, streamKey, dbGroup, ids...).Err(); err != nil {
			log.Printf("[QUEUE] ack: %v", err) // entries are redelivered; inserts are idempotent
		}
	}
}

// claimAbandoned moves entries that have been pending for claimIdle to this
// consumer's pending list and returns how many it moved. Needs Redis 6.2+.
func claimAbandoned(ctx context.Context, consumer string) (int, error) {
	total := 0
	start := "0-0"
	for {
		cctx, cancel := context.WithTimeout(ctx, opTimeout)
		ids, next, err := rdb.XAutoClaimJustID(cctx, &redis.XAutoClaimArgs{
			Stream: streamKey, Group: dbGroup, Consumer: consumer,
			MinIdle: claimIdle, Start: start, Count: readBatch,
		}).Result()
		cancel()
		total += len(ids)
		if err != nil || next == "0-0" || next == "" {
			return total, err
		}
		start = next
	}
}

// fanoutLoop reads new stream entries, updates the live snapshot and pushes
// them to WebSocket clients. Single instance, so a plain XREAD is enough.
func fanoutLoop() {
	ctx := context.Background()
	lastID := "$"
	for {
		res, err := rdb.XRead(ctx, &redis.XReadArgs{Streams: []string{streamKey, lastID}, Count: readBatch, Block: blockFor}).Result()
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil {
			log.Printf("[QUEUE] fan-out read: %v", err)
			time.Sleep(time.Second)
			continue
		}

		now := time.Now().UTC()
		latest := map[string][]hub.MetricPayload{}
		for _, s := range res {
			for _, m := range s.Messages {
				lastID = m.ID
				rs, err := decode(m)
				if err != nil {
					continue
				}
				byMachine := groupLive(rs, now)
				broadcast(byMachine)
				for id, p := range byMachine {
					latest[id] = append(latest[id], p...)
				}
			}
		}
		saveLatest(ctx, latest)
	}
}

func saveLatest(ctx context.Context, byMachine map[string][]hub.MetricPayload) {
	if len(byMachine) == 0 {
		return
	}
	pipe := rdb.Pipeline()
	for id, ps := range byMachine {
		fields := make(map[string]any, len(ps))
		for _, p := range ps {
			b, _ := json.Marshal(p)
			fields[p.MetricKey] = b // later readings in the batch win
		}
		key := latestPrefix + id
		pipe.HSet(ctx, key, fields)
		pipe.Expire(ctx, key, latestTTL)
		pipe.SAdd(ctx, latestMachines, id)
	}
	cctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	if _, err := pipe.Exec(cctx); err != nil {
		log.Printf("[QUEUE] save live snapshot: %v", err)
	}
}

// snapshot returns the latest live values as WebSocket frames (one
// []MetricPayload per machine), for "all" or a single machine ID.
func snapshot(machineID string) [][]byte {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()

	var ids []string
	if machineID == "all" {
		var err error
		if ids, err = rdb.SMembers(ctx, latestMachines).Result(); err != nil {
			log.Printf("[QUEUE] snapshot: %v", err)
			return nil
		}
	} else {
		ids = []string{machineID}
	}
	if len(ids) == 0 {
		return nil
	}

	pipe := rdb.Pipeline()
	cmds := make([]*redis.MapStringStringCmd, len(ids))
	for i, id := range ids {
		cmds[i] = pipe.HGetAll(ctx, latestPrefix+id)
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		log.Printf("[QUEUE] snapshot: %v", err)
		return nil
	}

	now := time.Now().UTC()
	var frames [][]byte
	var expired []any
	for i, cmd := range cmds {
		fields := cmd.Val()
		if len(fields) == 0 {
			expired = append(expired, ids[i])
			continue
		}
		var ps []hub.MetricPayload
		for _, raw := range fields {
			var p hub.MetricPayload
			if json.Unmarshal([]byte(raw), &p) == nil && now.Sub(p.Timestamp) <= LiveWindow {
				ps = append(ps, p)
			}
		}
		if len(ps) == 0 {
			continue
		}
		sort.Slice(ps, func(a, b int) bool { return ps[a].MetricKey < ps[b].MetricKey })
		if b, err := json.Marshal(ps); err == nil {
			frames = append(frames, b)
		}
	}
	if machineID == "all" && len(expired) > 0 {
		rdb.SRem(ctx, latestMachines, expired...)
	}
	return frames
}
